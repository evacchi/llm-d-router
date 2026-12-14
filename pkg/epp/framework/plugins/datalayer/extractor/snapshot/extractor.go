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
	"slices"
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

// Extract writes the entry's metrics into the endpoint's core Metrics. A metric
// absent from the entry loses its attribute and sample.
//
// Metrics has one UpdateTime for all its fields and no way to mark a single one
// absent: a cleared queue would read as an empty one. UpdateTime is therefore
// zero, as on an endpoint never measured, while a metric sent earlier is absent.
func (ext *Extractor) Extract(ctx context.Context, in fwkdl.PollInput[sourcesnapshot.SnapshotEntry]) error {
	ep := in.Endpoint
	clone := ep.GetMetrics().Clone()

	m := in.Payload.Metrics
	if m == nil {
		m = &sourcesnapshot.MetricValues{}
	}

	extractionTime := time.Now()
	// No previous samples: an entry carries every metric the endpoint has.
	samples := fwkdl.NewScalarSampleUpdate(nil, sampleOrigin, extractionTime, 0)
	updated, cleared := false, false

	if value, ok := validRatio(m.KVCacheUsage); ok {
		clone.KVCacheUsagePercent = value
		putBuiltinScalarAttribute(ep, extractormetrics.KVCacheUsagePercentKey, value)
		samples.Observe(fwkdl.ScalarFieldKVCacheUsagePercent, value)
		updated = true
	} else if clearBuiltinAttribute(ep, extractormetrics.KVCacheUsagePercentKey) {
		clone.KVCacheUsagePercent = 0
		cleared = true
	}

	// Core counts are integers; the attribute and the sample keep the fraction.
	if value, ok := validCount(m.WaitingQueueSize); ok {
		clone.WaitingQueueSize = int(value)
		putBuiltinScalarAttribute(ep, extractormetrics.WaitingQueueSizeKey, value)
		samples.Observe(fwkdl.ScalarFieldWaitingQueueSize, value)
		updated = true
	} else if clearBuiltinAttribute(ep, extractormetrics.WaitingQueueSizeKey) {
		clone.WaitingQueueSize = 0
		cleared = true
	}

	if value, ok := validCount(m.RunningRequests); ok {
		clone.RunningRequestsSize = int(value)
		putBuiltinScalarAttribute(ep, extractormetrics.RunningRequestsSizeKey, value)
		samples.Observe(fwkdl.ScalarFieldRunningRequestsSize, value)
		updated = true
	} else if clearBuiltinAttribute(ep, extractormetrics.RunningRequestsSizeKey) {
		clone.RunningRequestsSize = 0
		cleared = true
	}

	if !updated && !cleared {
		return nil
	}

	clone.ScalarSamples = samples.Result()
	clone.UpdateTime = extractionTime
	if cleared {
		clone.UpdateTime = time.Time{}
	}
	if trace := log.FromContext(ctx).V(logutil.TRACE); trace.Enabled() {
		trace.Info("Refreshed metrics from snapshot", "endpoint", ep.GetMetadata().ID, "metrics", clone)
	}
	ep.UpdateMetrics(clone)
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

// validCount reports the value of a raw count metric, or false when the value
// is absent, non-finite or negative and the metric is dropped.
func validCount(v *float64) (float64, bool) {
	if v == nil {
		return 0, false
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return 0, false
	}
	return *v, true
}

// putBuiltinScalarAttribute writes the built-in scalar metric attribute the
// scorers read. No custom metric mapping owns these keys for snapshots.
func putBuiltinScalarAttribute(ep fwkdl.Endpoint, key string, value float64) {
	slot := fwkdl.NewSlot[attrmetrics.ScalarMetricValue](attrmetrics.ScalarMetricDataKey(key))
	slot.Put(ep.GetAttributes(), attrmetrics.ScalarMetricValue(value))
}

// clearBuiltinAttribute makes the attribute read as absent and reports whether
// the endpoint ever had it. The key stays in the map, so later entries without
// the metric report true too.
func clearBuiltinAttribute(ep fwkdl.Endpoint, key string) bool {
	dataKey := attrmetrics.ScalarMetricDataKey(key)
	attrs := ep.GetAttributes()
	if !slices.Contains(attrs.Keys(), dataKey) {
		return false
	}

	// AttributeMap has no delete; a dynamic attribute resolving to nil is absent.
	absent := &fwkdl.DynamicAttribute{Get: func() fwkdl.Cloneable { return nil }}
	fwkdl.NewSlot[*fwkdl.DynamicAttribute](dataKey).Put(attrs, absent)
	return true
}
