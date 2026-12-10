/*
Copyright 2026 The llm-d Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package snapshot implements the extractor that writes the metrics carried by
// a pushed snapshot entry into the endpoint's core Metrics struct, the same
// fields core-metrics-extractor writes from scraped model-server metrics.
package snapshot

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	logutil "github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	attrmetrics "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/attribute/metrics"
	extractormetrics "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/extractor/metrics"
	sourcesnapshot "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/snapshot"
)

const SnapshotExtractorType = "snapshot-extractor"

// sampleOrigin identifies this extractor as the origin of the scalar samples
// it records. Samples recorded under another origin describe different
// metrics and are discarded on the first extraction under this origin.
const sampleOrigin = "snapshot-extractor"

// Extractor implements the snapshot-extractor plugin.
type Extractor struct {
	typedName fwkplugin.TypedName
}

var (
	_ fwkdl.PollingExtractor[sourcesnapshot.SnapshotEntry] = (*Extractor)(nil)
	_ fwkplugin.ProducerPlugin                             = (*Extractor)(nil)
)

// Factory is the plugin factory for snapshot-extractor.
func Factory(name string, _ *json.Decoder, _ fwkplugin.Handle) (fwkplugin.Plugin, error) {
	if name == "" {
		name = SnapshotExtractorType
	}
	return &Extractor{typedName: fwkplugin.TypedName{Type: SnapshotExtractorType, Name: name}}, nil
}

// TypedName returns the type and name of the plugin.
func (ext *Extractor) TypedName() fwkplugin.TypedName { return ext.typedName }

// Produces declares the built-in scalar metric attributes and scalar samples
// stored on the endpoint, plus nothing else: ActiveModels and the cache
// capacity fields are not fed from a snapshot.
func (ext *Extractor) Produces() map[fwkplugin.DataKey]any {
	return map[fwkplugin.DataKey]any{
		attrmetrics.ScalarMetricDataKey(extractormetrics.KVCacheUsagePercentKey): attrmetrics.ScalarMetricValue(0),
		attrmetrics.ScalarMetricDataKey(extractormetrics.WaitingQueueSizeKey):    attrmetrics.ScalarMetricValue(0),
		attrmetrics.ScalarMetricDataKey(extractormetrics.RunningRequestsSizeKey): attrmetrics.ScalarMetricValue(0),
		attrmetrics.ScalarSampleDataKey(fwkdl.ScalarFieldWaitingQueueSize):       fwkdl.ScalarSample{},
		attrmetrics.ScalarSampleDataKey(fwkdl.ScalarFieldRunningRequestsSize):    fwkdl.ScalarSample{},
		attrmetrics.ScalarSampleDataKey(fwkdl.ScalarFieldKVCacheUsagePercent):    fwkdl.ScalarSample{},
	}
}

// Extract writes the entry's metrics into the endpoint's core Metrics and
// sets UpdateTime to the extraction time when at least one metric was
// observed. A metric absent from the entry keeps its previous value, and its
// sample time does not advance.
func (ext *Extractor) Extract(ctx context.Context, in fwkdl.PollInput[sourcesnapshot.SnapshotEntry]) error {
	ep := in.Endpoint
	entry := in.Payload
	current := ep.GetMetrics()
	clone := current.Clone()

	extractionTime := time.Now()
	samples := fwkdl.NewScalarSampleUpdate(clone.ScalarSamples, sampleOrigin, extractionTime, 0)
	updated := false

	if m := entry.Metrics; m != nil {
		if value, ok := validRatio(m.KVCacheUsage); ok {
			clone.KVCacheUsagePercent = value
			putBuiltinScalarAttribute(ep, extractormetrics.KVCacheUsagePercentKey, value)
			samples.Observe(fwkdl.ScalarFieldKVCacheUsagePercent, value)
			updated = true
		}
		if value, ok := validCount(m.WaitingQueueSize); ok {
			clone.WaitingQueueSize = value
			putBuiltinScalarAttribute(ep, extractormetrics.WaitingQueueSizeKey, float64(value))
			samples.Observe(fwkdl.ScalarFieldWaitingQueueSize, float64(value))
			updated = true
		}
		if value, ok := validCount(m.RunningRequests); ok {
			clone.RunningRequestsSize = value
			putBuiltinScalarAttribute(ep, extractormetrics.RunningRequestsSizeKey, float64(value))
			samples.Observe(fwkdl.ScalarFieldRunningRequestsSize, float64(value))
			updated = true
		}
	}

	clone.ScalarSamples = samples.Result()
	if updated {
		clone.UpdateTime = extractionTime
		if trace := log.FromContext(ctx).V(logutil.TRACE); trace.Enabled() {
			trace.Info("Refreshed metrics from snapshot", "endpoint", ep.GetMetadata().ID, "metrics", clone)
		}
	}
	if updated || clone.ScalarSamples != current.ScalarSamples {
		ep.UpdateMetrics(clone)
	}
	return nil
}

// validRatio reports the clamped kvCacheUsage, or false when the value is
// absent, non-finite or negative and the metric is dropped.
func validRatio(v *float64) (float64, bool) {
	if v == nil {
		return 0, false
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return 0, false
	}
	return min(*v, 1), true
}

// validCount reports the value of a raw count metric, truncated like a
// scraped gauge, or false when the value is non-finite or negative and the
// metric is dropped.
func validCount(v *float64) (int, bool) {
	if v == nil {
		return 0, false
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return 0, false
	}
	return int(*v), true
}

// putBuiltinScalarAttribute writes the built-in scalar metric attribute the
// scorers read. No custom metric mapping owns these keys for snapshots.
func putBuiltinScalarAttribute(ep fwkdl.Endpoint, key string, value float64) {
	slot := fwkdl.NewSlot[attrmetrics.ScalarMetricValue](attrmetrics.ScalarMetricDataKey(key))
	slot.Put(ep.GetAttributes(), attrmetrics.ScalarMetricValue(value))
}
