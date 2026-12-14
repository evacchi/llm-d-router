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
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	"github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

const exampleSnapshot = `{
  "version": 1,
  "endpoints": [
    {
      "namespace": "east",
      "name": "pool-a",
      "address": "10.0.0.12",
      "port": "8000",
      "labels": {"site": "east"},
      "phase": "Available",
      "metrics": {
        "kvCacheUsage": 0.4,
        "waitingQueueSize": 3,
        "runningRequests": 5
      }
    }
  ]
}`

// recordingNotifier captures Upsert and Delete calls for assertions.
type recordingNotifier struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingNotifier) Upsert(meta *fwkdl.EndpointMetadata) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, "upsert:"+meta.ID.String()+":"+meta.Address+":"+meta.Port)
}

func (r *recordingNotifier) Delete(id types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, "delete:"+id.String())
}

func (r *recordingNotifier) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func newSource(t *testing.T, paramsJSON string) *SnapshotSource {
	t.Helper()
	params := func() *json.Decoder {
		if paramsJSON == "" {
			return nil
		}
		return json.NewDecoder(strings.NewReader(paramsJSON))
	}()
	p, err := Factory(PluginType, params, nil)
	require.NoError(t, err)
	return p.(*SnapshotSource)
}

// bind binds a recording notifier to the source the way Start does, but
// synchronously, so tests do not race the Start goroutine.
func bind(src *SnapshotSource) *recordingNotifier {
	n := &recordingNotifier{}
	src.mu.Lock()
	defer src.mu.Unlock()
	src.notifier = n
	return n
}

func apply(t *testing.T, src *SnapshotSource, body string) ApplyResult {
	t.Helper()
	result, err := src.ApplySnapshot(t.Context(), []byte(body))
	require.NoError(t, err)
	return result
}

func TestFactoryDefaults(t *testing.T) {
	src := newSource(t, "")
	require.Equal(t, defaultMaxAge, src.maxAge)
	require.Equal(t, PluginType, src.TypedName().Type)
	require.Equal(t, PluginType, src.TypedName().Name)

	src = newSource(t, `{"maxAge":"5s"}`)
	require.Equal(t, 5*time.Second, src.maxAge)

	for _, params := range []string{`{"maxAge":"nope"}`, `{"maxAge":"-1s"}`, `{"maxAge":"0s"}`} {
		p, err := Factory(PluginType, json.NewDecoder(strings.NewReader(params)), nil)
		require.Error(t, err, params)
		require.Nil(t, p)
	}
}

func TestDecodeSnapshot(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr string // empty means the snapshot is accepted
		reason  string
	}{
		{name: "example", body: exampleSnapshot},
		{name: "empty body", body: "", wantErr: "empty body", reason: metrics.SnapshotRejectionMalformed},
		{name: "whitespace body", body: "   \n", wantErr: "empty body", reason: metrics.SnapshotRejectionMalformed},
		{name: "not json", body: "{nope", wantErr: "invalid snapshot", reason: metrics.SnapshotRejectionMalformed},
		{name: "array body", body: "[]", wantErr: "invalid snapshot", reason: metrics.SnapshotRejectionMalformed},
		{name: "missing version", body: `{"endpoints":[]}`, wantErr: "version", reason: metrics.SnapshotRejectionVersion},
		{name: "unknown version", body: `{"version":2,"endpoints":[]}`, wantErr: "version", reason: metrics.SnapshotRejectionVersion},
		{name: "unknown fields ignored", body: `{"version":1,"future":{"x":1},"endpoints":[{"namespace":"n","name":"n","address":"a","port":"1","newField":true}]}`},
		{name: "missing namespace", body: `{"version":1,"endpoints":[{"name":"n","address":"a","port":"1"}]}`, wantErr: "namespace is required", reason: metrics.SnapshotRejectionMalformed},
		{name: "missing name", body: `{"version":1,"endpoints":[{"namespace":"ns","address":"a","port":"1"}]}`, wantErr: "name is required", reason: metrics.SnapshotRejectionMalformed},
		{name: "no address or port", body: `{"version":1,"endpoints":[{"namespace":"ns","name":"n"}]}`},
		{name: "port without address", body: `{"version":1,"endpoints":[{"namespace":"ns","name":"n","port":"1"}]}`, wantErr: "address and port go together", reason: metrics.SnapshotRejectionMalformed},
		{name: "address without port", body: `{"version":1,"endpoints":[{"namespace":"ns","name":"n","address":"a"}]}`, wantErr: "address and port go together", reason: metrics.SnapshotRejectionMalformed},
		{name: "non-numeric port", body: `{"version":1,"endpoints":[{"namespace":"ns","name":"n","address":"a","port":"http"}]}`, wantErr: "invalid port", reason: metrics.SnapshotRejectionMalformed},
		{name: "port out of range", body: `{"version":1,"endpoints":[{"namespace":"ns","name":"n","address":"a","port":"65536"}]}`, wantErr: "invalid port", reason: metrics.SnapshotRejectionMalformed},
		{name: "unknown phase", body: `{"version":1,"endpoints":[{"namespace":"ns","name":"n","address":"a","port":"1","phase":"Warmup"}]}`, wantErr: "unknown phase", reason: metrics.SnapshotRejectionMalformed},
		{name: "duplicate endpoint", body: `{"version":1,"endpoints":[{"namespace":"ns","name":"n","address":"a","port":"1"},{"namespace":"ns","name":"n","address":"b","port":"2"}]}`, wantErr: "duplicate endpoint", reason: metrics.SnapshotRejectionMalformed},
		{name: "phase defaults to available", body: `{"version":1,"endpoints":[{"namespace":"ns","name":"n","address":"a","port":"1"}]}`},
		{name: "all phases accepted", body: `{"version":1,"endpoints":[
			{"namespace":"ns","name":"a","address":"a","port":"1","phase":"Pending"},
			{"namespace":"ns","name":"b","address":"a","port":"1","phase":"Degraded"},
			{"namespace":"ns","name":"c","address":"a","port":"1","phase":"Unavailable"},
			{"namespace":"ns","name":"d","address":"a","port":"1","phase":"Available"}
		]}`},
		{name: "metrics optional", body: `{"version":1,"endpoints":[{"namespace":"ns","name":"n","address":"a","port":"1"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := DecodeSnapshot([]byte(tc.body))
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.NotNil(t, snap)
				return
			}
			require.Error(t, err)
			var rejection *Rejection
			require.ErrorAs(t, err, &rejection)
			require.Contains(t, rejection.Error(), tc.wantErr)
			require.Equal(t, tc.reason, rejection.Reason)
		})
	}
}

const twoEndpointsSnapshot = `{
  "version": 1,
  "endpoints": [
    {"namespace": "ns", "name": "a", "address": "10.0.0.1", "port": "8000"},
    {"namespace": "ns", "name": "b", "address": "10.0.0.2", "port": "8000", "phase": "Available"}
  ]
}`

func TestApplySnapshotBeforeStart(t *testing.T) {
	src := newSource(t, "")
	_, err := src.ApplySnapshot(t.Context(), []byte(exampleSnapshot))
	require.ErrorIs(t, err, ErrNotStarted)
}

func TestStartRequiresNotifier(t *testing.T) {
	src := newSource(t, "")
	require.Error(t, src.Start(t.Context(), nil))
}

func TestStartStopsOnContextCancel(t *testing.T) {
	src := newSource(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() { errCh <- src.Start(ctx, &recordingNotifier{}) }()
	cancel()
	require.NoError(t, <-errCh)
}

func TestFirstSnapshotAppliesSetAndClosesReady(t *testing.T) {
	src := newSource(t, "")
	notifier := bind(src)

	select {
	case <-src.Ready():
		t.Fatal("ready closed before the first snapshot")
	default:
	}

	result := apply(t, src, twoEndpointsSnapshot)
	require.Equal(t, ApplyResult{Endpoints: 2, Added: 2, Removed: 0}, result)

	require.Equal(t, []string{
		"upsert:ns/a:10.0.0.1:8000",
		"upsert:ns/b:10.0.0.2:8000",
	}, notifier.snapshot())

	select {
	case <-src.Ready():
	default:
		t.Fatal("ready not closed after the first snapshot")
	}
}

func TestEndpointWithoutAddressHasNoMetricsHost(t *testing.T) {
	md := endpointMetadata(&SnapshotEntry{Namespace: "east", Name: "pool-a"})
	require.Equal(t, "east/pool-a", md.ID.String())
	require.Empty(t, md.GetMetricsHost())
}

func TestSnapshotReplacesFullSet(t *testing.T) {
	src := newSource(t, "")
	notifier := bind(src)
	apply(t, src, twoEndpointsSnapshot)

	notifier.calls = nil
	result := apply(t, src, `{
  "version": 1,
  "endpoints": [
    {"namespace": "ns", "name": "b", "address": "10.0.0.2", "port": "8000"},
    {"namespace": "ns", "name": "c", "address": "10.0.0.3", "port": "8000"}
  ]
}`)
	require.Equal(t, ApplyResult{Endpoints: 2, Added: 1, Removed: 1}, result)
	// Upserts first, then deletes. Every entry is upserted, even unchanged ones.
	require.Equal(t, []string{
		"upsert:ns/b:10.0.0.2:8000",
		"upsert:ns/c:10.0.0.3:8000",
		"delete:ns/a",
	}, notifier.snapshot())
}

func TestEmptySnapshotRemovesEverything(t *testing.T) {
	src := newSource(t, "")
	notifier := bind(src)
	apply(t, src, twoEndpointsSnapshot)

	notifier.calls = nil
	result := apply(t, src, `{"version":1,"endpoints":[]}`)
	require.Equal(t, ApplyResult{Endpoints: 0, Added: 0, Removed: 2}, result)
	require.Equal(t, []string{"delete:ns/a", "delete:ns/b"}, notifier.snapshot())
}

func TestUnknownFieldsSnapshotAccepted(t *testing.T) {
	src := newSource(t, "")
	bind(src)
	result := apply(t, src, `{
  "version": 1,
  "endpoints": [
    {"namespace": "ns", "name": "a", "address": "10.0.0.1", "port": "8000", "futureField": {"nested": true}}
  ],
  "anotherFutureField": "ignored"
}`)
	require.Equal(t, 1, result.Endpoints)
}

type recordingExtractor struct {
	name  string
	err   error
	panic string

	mu    sync.Mutex
	calls []SnapshotEntry
}

func (r *recordingExtractor) TypedName() fwkplugin.TypedName {
	return fwkplugin.TypedName{Type: "recording", Name: r.name}
}

func (r *recordingExtractor) Extract(_ context.Context, in fwkdl.PollInput[SnapshotEntry]) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.panic != "" {
		panic(r.panic)
	}
	r.calls = append(r.calls, in.Payload)
	return r.err
}

func (r *recordingExtractor) entries() []SnapshotEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]SnapshotEntry(nil), r.calls...)
}

func dispatchTestEndpoint() fwkdl.Endpoint {
	return fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:      types.NamespacedName{Namespace: "ns", Name: "a"},
		Name:    "a",
		Address: "10.0.0.1",
		Port:    "8000",
	}, nil)
}

func applyOneEndpoint(t *testing.T, src *SnapshotSource, metrics string) {
	t.Helper()
	body := `{"version":1,"endpoints":[{"namespace":"ns","name":"a","address":"10.0.0.1","port":"8000","metrics":` + metrics + `}]}`
	apply(t, src, body)
}

func TestDispatchRunsExtractorsOncePerSnapshot(t *testing.T) {
	src := newSource(t, "")
	bind(src)
	ext := &recordingExtractor{name: "rec"}
	require.NoError(t, src.AppendExtractor(ext))

	applyOneEndpoint(t, src, `{"kvCacheUsage":0.5,"waitingQueueSize":2,"runningRequests":4}`)
	ep := dispatchTestEndpoint()

	require.NoError(t, src.Dispatch(t.Context(), ep))
	require.NoError(t, src.Dispatch(t.Context(), ep))
	entries := ext.entries()
	require.Len(t, entries, 1)
	require.NotNil(t, entries[0].Metrics)
	require.Equal(t, 0.5, *entries[0].Metrics.KVCacheUsage)

	// A new snapshot re-arms dispatch for the same endpoint.
	applyOneEndpoint(t, src, `{"kvCacheUsage":0.9}`)
	require.NoError(t, src.Dispatch(t.Context(), ep))
	entries = ext.entries()
	require.Len(t, entries, 2)
	require.Equal(t, 0.9, *entries[1].Metrics.KVCacheUsage)
}

func TestDispatchWithoutEntryFailsPoll(t *testing.T) {
	src := newSource(t, "")
	bind(src)
	err := src.Dispatch(t.Context(), dispatchTestEndpoint())
	require.Error(t, err)
}

func TestDispatchUnavailablePhaseFailsPoll(t *testing.T) {
	src := newSource(t, "")
	bind(src)
	apply(t, src, `{"version":1,"endpoints":[{"namespace":"ns","name":"a","address":"10.0.0.1","port":"8000","phase":"Unavailable"}]}`)
	err := src.Dispatch(t.Context(), dispatchTestEndpoint())
	require.Error(t, err)
	require.Contains(t, err.Error(), "unavailable")
}

func TestDispatchStaleEntryFailsPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newSource(t, `{"maxAge":"30s"}`)
		bind(src)
		applyOneEndpoint(t, src, `{"kvCacheUsage":0.5}`)
		time.Sleep(31 * time.Second)
		err := src.Dispatch(t.Context(), dispatchTestEndpoint())
		require.Error(t, err)
		require.Contains(t, err.Error(), "stale")
	})
}

func TestDispatchFreshEntryWithinMaxAgeRunsExtractors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newSource(t, `{"maxAge":"30s"}`)
		bind(src)
		ext := &recordingExtractor{name: "rec"}
		require.NoError(t, src.AppendExtractor(ext))
		applyOneEndpoint(t, src, `{"kvCacheUsage":0.5}`)
		time.Sleep(29 * time.Second)
		require.NoError(t, src.Dispatch(t.Context(), dispatchTestEndpoint()))
		require.Len(t, ext.entries(), 1)
	})
}

func TestDispatchExtractorFailureIsNotPollFailure(t *testing.T) {
	src := newSource(t, "")
	bind(src)
	ext := &recordingExtractor{name: "rec", err: errFake}
	require.NoError(t, src.AppendExtractor(ext))
	applyOneEndpoint(t, src, `{"kvCacheUsage":0.5}`)
	require.NoError(t, src.Dispatch(t.Context(), dispatchTestEndpoint()))
}

func TestDispatchExtractorPanicIsNotPollFailure(t *testing.T) {
	src := newSource(t, "")
	bind(src)
	ext := &recordingExtractor{name: "rec", panic: "boom"}
	require.NoError(t, src.AppendExtractor(ext))
	applyOneEndpoint(t, src, `{"kvCacheUsage":0.5}`)
	require.NoError(t, src.Dispatch(t.Context(), dispatchTestEndpoint()))
}

var errFake = errors.New("fake extract error")

func TestAppendExtractorRejectsNonTypedExtractor(t *testing.T) {
	src := newSource(t, "")
	other := newSource(t, "")
	require.Error(t, src.AppendExtractor(other))
}

func TestDispatchAppliesLatestEntry(t *testing.T) {
	src := newSource(t, "")
	bind(src)
	ext := &recordingExtractor{name: "rec"}
	require.NoError(t, src.AppendExtractor(ext))

	applyOneEndpoint(t, src, `{"kvCacheUsage":0.5}`)
	applyOneEndpoint(t, src, `{"kvCacheUsage":0.7}`)
	require.NoError(t, src.Dispatch(t.Context(), dispatchTestEndpoint()))
	entries := ext.entries()
	require.Len(t, entries, 1)
	require.Equal(t, 0.7, *entries[0].Metrics.KVCacheUsage)
}

func TestMailboxDropsEndpointsTheSnapshotOmits(t *testing.T) {
	src := newSource(t, "")
	bind(src)
	apply(t, src, twoEndpointsSnapshot)
	apply(t, src, `{"version":1,"endpoints":[{"namespace":"ns","name":"b","address":"10.0.0.2","port":"8000"}]}`)
	src.mu.Lock()
	defer src.mu.Unlock()
	require.NotContains(t, src.mailbox, types.NamespacedName{Namespace: "ns", Name: "a"})
	require.Contains(t, src.mailbox, types.NamespacedName{Namespace: "ns", Name: "b"})
}

func TestDumpStateReportsPhaseAndAge(t *testing.T) {
	src := newSource(t, "")
	bind(src)
	apply(t, src, twoEndpointsSnapshot)

	raw, err := src.DumpState()
	require.NoError(t, err)
	var state snapshotState
	require.NoError(t, json.Unmarshal(raw, &state))
	require.Equal(t, 2, state.TotalEndpoints)
	require.Len(t, state.Endpoints, 2)
	require.Equal(t, "a", strings.SplitN(state.Endpoints[0].Endpoint, "/", 2)[1])
	require.Equal(t, "Available", state.Endpoints[0].Phase)

	// Endpoints are sorted by ID.
	require.True(t, state.Endpoints[0].Endpoint < state.Endpoints[1].Endpoint)
}
