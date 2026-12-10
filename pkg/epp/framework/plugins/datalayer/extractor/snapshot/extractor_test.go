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

package snapshot

import (
	"context"
	"math"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	attrmetrics "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/attribute/metrics"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/extractor/metrics"
	sourcemetrics "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/metrics"
	sourcesnapshot "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/snapshot"
)

func newEndpoint() fwkdl.Endpoint {
	return fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{Name: "ep"}, nil)
}

func newExtractor(t *testing.T) *Extractor {
	t.Helper()
	p, err := Factory(SnapshotExtractorType, nil, nil)
	require.NoError(t, err)
	return p.(*Extractor)
}

func payload(kvCacheUsage, waitingQueueSize, runningRequests *float64) sourcesnapshot.SnapshotEntry {
	return sourcesnapshot.SnapshotEntry{
		Namespace: "ns",
		Name:      "ep",
		Address:   "10.0.0.1",
		Port:      "8000",
		Phase:     "Available",
		Metrics:   &sourcesnapshot.MetricValues{KVCacheUsage: kvCacheUsage, WaitingQueueSize: waitingQueueSize, RunningRequests: runningRequests},
	}
}

func extract(t *testing.T, ext *Extractor, ep fwkdl.Endpoint, entry sourcesnapshot.SnapshotEntry) {
	t.Helper()
	err := ext.Extract(context.Background(), fwkdl.PollInput[sourcesnapshot.SnapshotEntry]{Payload: entry, Endpoint: ep})
	require.NoError(t, err)
}

func TestExtractWritesMetricsAttributesAndSamples(t *testing.T) {
	ext := newExtractor(t)
	ep := newEndpoint()
	extract(t, ext, ep, payload(ptr.To(0.4), ptr.To(3.0), ptr.To(5.0)))

	m := ep.GetMetrics()
	require.Equal(t, 0.4, m.KVCacheUsagePercent)
	require.Equal(t, 3, m.WaitingQueueSize)
	require.Equal(t, 5, m.RunningRequestsSize)
	require.False(t, m.UpdateTime.IsZero())

	attrs := ep.GetAttributes()
	for _, key := range []string{metrics.KVCacheUsagePercentKey, metrics.WaitingQueueSizeKey, metrics.RunningRequestsSizeKey} {
		value, ok := attrmetrics.ReadScalarMetricValue(attrs, attrmetrics.ScalarMetricDataKey(key))
		require.True(t, ok, key)
		require.Greater(t, float64(value), 0.0, key)
	}
	kv, _ := attrmetrics.ReadScalarMetricValue(attrs, attrmetrics.ScalarMetricDataKey(metrics.KVCacheUsagePercentKey))
	require.Equal(t, 0.4, float64(kv))

	for field, want := range map[fwkdl.ScalarField]float64{
		fwkdl.ScalarFieldKVCacheUsagePercent: 0.4,
		fwkdl.ScalarFieldWaitingQueueSize:    3,
		fwkdl.ScalarFieldRunningRequestsSize: 5,
	} {
		sample, ok := m.ScalarSample(field)
		require.True(t, ok, field)
		require.Equal(t, want, sample.Value)
	}
}

func TestExtractWithoutMetricsLeavesEndpointUntouched(t *testing.T) {
	ext := newExtractor(t)
	ep := newEndpoint()

	entry := payload(nil, nil, nil)
	entry.Metrics = nil
	extract(t, ext, ep, entry)
	m := ep.GetMetrics()
	require.Equal(t, 0.0, m.KVCacheUsagePercent)
	require.Equal(t, 0, m.WaitingQueueSize)
	require.True(t, m.UpdateTime.IsZero())
	_, ok := m.ScalarSample(fwkdl.ScalarFieldWaitingQueueSize)
	require.False(t, ok)
}

func TestExtractDropsInvalidValuesAndKeepsPrevious(t *testing.T) {
	ext := newExtractor(t)
	ep := newEndpoint()
	extract(t, ext, ep, payload(ptr.To(0.5), ptr.To(2.0), ptr.To(4.0)))
	before := ep.GetMetrics().Clone()

	invalid := []sourcesnapshot.MetricValues{
		{KVCacheUsage: ptr.To(math.NaN()), WaitingQueueSize: ptr.To(float64(math.Inf(1))), RunningRequests: ptr.To(-1.0)},
		{KVCacheUsage: ptr.To(-0.1), WaitingQueueSize: ptr.To(-1.0), RunningRequests: ptr.To(float64(math.NaN()))},
		{KVCacheUsage: ptr.To(float64(math.Inf(-1))), WaitingQueueSize: ptr.To(float64(math.NaN())), RunningRequests: ptr.To(float64(math.Inf(1)))},
	}
	for _, metrics := range invalid {
		extract(t, ext, ep, payload(metrics.KVCacheUsage, metrics.WaitingQueueSize, metrics.RunningRequests))
		got := ep.GetMetrics()
		require.Equal(t, before.KVCacheUsagePercent, got.KVCacheUsagePercent)
		require.Equal(t, before.WaitingQueueSize, got.WaitingQueueSize)
		require.Equal(t, before.RunningRequestsSize, got.RunningRequestsSize)
	}
}

func TestExtractClampsKVCacheUsageToUnitInterval(t *testing.T) {
	ext := newExtractor(t)
	ep := newEndpoint()
	extract(t, ext, ep, payload(ptr.To(1.5), nil, nil))
	require.Equal(t, 1.0, ep.GetMetrics().KVCacheUsagePercent)

	ep = newEndpoint()
	extract(t, ext, ep, payload(ptr.To(0.0), nil, nil))
	require.Equal(t, 0.0, ep.GetMetrics().KVCacheUsagePercent)
}

func TestExtractTruncatesFractionalCounts(t *testing.T) {
	ext := newExtractor(t)
	ep := newEndpoint()
	extract(t, ext, ep, payload(nil, ptr.To(3.9), ptr.To(5.7)))
	m := ep.GetMetrics()
	require.Equal(t, 3, m.WaitingQueueSize)
	require.Equal(t, 5, m.RunningRequestsSize)
}

func TestExtractUpdateTimeOnlyAdvancesOnObservation(t *testing.T) {
	ext := newExtractor(t)
	ep := newEndpoint()

	entry := payload(nil, nil, nil)
	entry.Metrics = nil
	extract(t, ext, ep, entry)
	require.True(t, ep.GetMetrics().UpdateTime.IsZero())

	extract(t, ext, ep, payload(ptr.To(0.1), nil, nil))
	first := ep.GetMetrics().UpdateTime
	require.False(t, first.IsZero())

	extract(t, ext, ep, entry)
	require.Equal(t, first, ep.GetMetrics().UpdateTime)
}

func TestExtractDiscardsSamplesFromAnotherOrigin(t *testing.T) {
	mapping, err := metrics.NewMapping("vllm:num_requests_waiting", "", "", "", "")
	require.NoError(t, err)
	registry := metrics.NewMappingRegistry()
	require.NoError(t, registry.Register(metrics.DefaultEngineType, mapping))
	core, err := metrics.NewCoreMetricsExtractor(registry, "")
	require.NoError(t, err)

	families := sourcemetrics.PrometheusMetricMap{
		"vllm:num_requests_waiting": &dto.MetricFamily{
			Type:   dto.MetricType_GAUGE.Enum(),
			Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: ptr.To(3.0)}}},
		},
	}

	ep := newEndpoint()
	require.NoError(t, core.Extract(context.Background(), fwkdl.PollInput[sourcemetrics.PrometheusMetricMap]{Payload: families, Endpoint: ep}))
	_, ok := ep.GetMetrics().ScalarSample(fwkdl.ScalarFieldWaitingQueueSize)
	require.True(t, ok)

	// A snapshot poll that observes nothing drops the foreign-origin samples;
	// the count itself is kept.
	extract(t, newExtractor(t), ep, payload(nil, ptr.To(math.NaN()), nil))
	m := ep.GetMetrics()
	require.Equal(t, 3, m.WaitingQueueSize)
	_, ok = m.ScalarSample(fwkdl.ScalarFieldWaitingQueueSize)
	require.False(t, ok)

	// A valid observation re-arms the sample under the snapshot origin.
	extract(t, newExtractor(t), ep, payload(nil, ptr.To(7.0), nil))
	sample, ok := ep.GetMetrics().ScalarSample(fwkdl.ScalarFieldWaitingQueueSize)
	require.True(t, ok)
	require.Equal(t, 7.0, sample.Value)
}

func TestExtractParityWithCoreMetricsExtractor(t *testing.T) {
	mapping, err := metrics.NewMapping("vllm:num_requests_waiting", "vllm:num_requests_running", "vllm:kv_cache_usage_perc", "", "")
	require.NoError(t, err)
	registry := metrics.NewMappingRegistry()
	require.NoError(t, registry.Register(metrics.DefaultEngineType, mapping))
	core, err := metrics.NewCoreMetricsExtractor(registry, "")
	require.NoError(t, err)

	families := sourcemetrics.PrometheusMetricMap{
		"vllm:num_requests_waiting": &dto.MetricFamily{
			Type:   dto.MetricType_GAUGE.Enum(),
			Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: ptr.To(3.0)}}},
		},
		"vllm:num_requests_running": &dto.MetricFamily{
			Type:   dto.MetricType_GAUGE.Enum(),
			Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: ptr.To(5.0)}}},
		},
		"vllm:kv_cache_usage_perc": &dto.MetricFamily{
			Type:   dto.MetricType_GAUGE.Enum(),
			Metric: []*dto.Metric{{Gauge: &dto.Gauge{Value: ptr.To(0.4)}}},
		},
	}

	scrapeEP := newEndpoint()
	require.NoError(t, core.Extract(context.Background(), fwkdl.PollInput[sourcemetrics.PrometheusMetricMap]{Payload: families, Endpoint: scrapeEP}))

	snapEP := newEndpoint()
	extract(t, newExtractor(t), snapEP, payload(ptr.To(0.4), ptr.To(3.0), ptr.To(5.0)))

	scraped, snapshotted := scrapeEP.GetMetrics(), snapEP.GetMetrics()
	require.Equal(t, scraped.KVCacheUsagePercent, snapshotted.KVCacheUsagePercent)
	require.Equal(t, scraped.WaitingQueueSize, snapshotted.WaitingQueueSize)
	require.Equal(t, scraped.RunningRequestsSize, snapshotted.RunningRequestsSize)
}

func TestProducesDeclaresKeys(t *testing.T) {
	ext := newExtractor(t)
	keys := ext.Produces()
	require.Len(t, keys, 6)
	for _, key := range []string{metrics.KVCacheUsagePercentKey, metrics.WaitingQueueSizeKey, metrics.RunningRequestsSizeKey} {
		require.Contains(t, keys, attrmetrics.ScalarMetricDataKey(key))
	}
	for _, field := range []fwkdl.ScalarField{
		fwkdl.ScalarFieldWaitingQueueSize,
		fwkdl.ScalarFieldRunningRequestsSize,
		fwkdl.ScalarFieldKVCacheUsagePercent,
	} {
		require.Contains(t, keys, attrmetrics.ScalarSampleDataKey(field))
	}
}
