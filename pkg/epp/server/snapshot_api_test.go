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

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	sourcesnapshot "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/snapshot"
	"github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

type recordingNotifier struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingNotifier) Upsert(meta *fwkdl.EndpointMetadata) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, "upsert:"+meta.ID.String())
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

type fakeApplier struct {
	result sourcesnapshot.ApplyResult
	err    error
	body   []byte
	calls  int
}

func (f *fakeApplier) ApplySnapshot(_ context.Context, body []byte) (sourcesnapshot.ApplyResult, error) {
	f.calls++
	f.body = body
	return f.result, f.err
}

func doRequest(t *testing.T, handler http.Handler, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, SnapshotAPIPath, strings.NewReader(body))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func TestSnapshotAPIRequiresPost(t *testing.T) {
	const source = "snapshot-api-test-method"
	metrics.Reset()
	handler := NewSnapshotAPIHandler(&fakeApplier{}, source)

	response := doRequest(t, handler, http.MethodGet, "")
	require.Equal(t, http.StatusMethodNotAllowed, response.Code)
	require.Equal(t, http.MethodPost, response.Header().Get("Allow"))
}

func TestSnapshotAPIAppliesSnapshot(t *testing.T) {
	const source = "snapshot-api-test-apply"
	metrics.Reset()
	before := promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotAppliedTotal.WithLabelValues(source))

	applier := &fakeApplier{result: sourcesnapshot.ApplyResult{Endpoints: 2, Added: 2, Removed: 1}}
	handler := NewSnapshotAPIHandler(applier, source)

	response := doRequest(t, handler, http.MethodPost, `{"version":1,"endpoints":[]}`)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "application/json", response.Header().Get("Content-Type"))
	require.Equal(t, `{"endpoints":2,"added":2,"removed":1}`, strings.TrimSpace(response.Body.String()))
	require.Equal(t, `{"version":1,"endpoints":[]}`, string(applier.body))

	after := promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotAppliedTotal.WithLabelValues(source))
	require.Equal(t, before+1, after)
}

func TestSnapshotAPIRejectsMalformedBody(t *testing.T) {
	const source = "snapshot-api-test-malformed"
	metrics.Reset()
	before := promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotRejectedTotal.WithLabelValues(source, metrics.SnapshotRejectionMalformed))

	applier := &fakeApplier{err: &sourcesnapshot.Rejection{Reason: metrics.SnapshotRejectionMalformed, Err: errors.New("snapshot body must not be empty")}}
	handler := NewSnapshotAPIHandler(applier, source)

	response := doRequest(t, handler, http.MethodPost, "")
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Contains(t, response.Body.String(), "must not be empty")

	after := promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotRejectedTotal.WithLabelValues(source, metrics.SnapshotRejectionMalformed))
	require.Equal(t, before+1, after)
}

func TestSnapshotAPIRejectsUnsupportedVersion(t *testing.T) {
	const source = "snapshot-api-test-version"
	metrics.Reset()
	before := promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotRejectedTotal.WithLabelValues(source, metrics.SnapshotRejectionVersion))

	applier := &fakeApplier{err: &sourcesnapshot.Rejection{Reason: metrics.SnapshotRejectionVersion, Err: fmt.Errorf("unsupported snapshot version 2, want %d", sourcesnapshot.SnapshotVersion)}}
	handler := NewSnapshotAPIHandler(applier, source)

	response := doRequest(t, handler, http.MethodPost, `{"version":2,"endpoints":[]}`)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Contains(t, response.Body.String(), "unsupported snapshot version")

	after := promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotRejectedTotal.WithLabelValues(source, metrics.SnapshotRejectionVersion))
	require.Equal(t, before+1, after)
}

func TestSnapshotAPIRejectsOversizedBody(t *testing.T) {
	const source = "snapshot-api-test-too-large"
	metrics.Reset()
	before := promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotRejectedTotal.WithLabelValues(source, metrics.SnapshotRejectionTooLarge))

	handler := NewSnapshotAPIHandler(&fakeApplier{}, source)

	req := httptest.NewRequest(http.MethodPost, SnapshotAPIPath, strings.NewReader(strings.Repeat("x", maxSnapshotBytes+1)))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, recorder.Code)

	after := promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotRejectedTotal.WithLabelValues(source, metrics.SnapshotRejectionTooLarge))
	require.Equal(t, before+1, after)
}

func TestSnapshotAPIReportsUnavailableUntilSourceStarts(t *testing.T) {
	const source = "snapshot-api-test-not-started"
	metrics.Reset()
	handler := NewSnapshotAPIHandler(&fakeApplier{err: sourcesnapshot.ErrNotStarted}, source)

	response := doRequest(t, handler, http.MethodPost, `{"version":1,"endpoints":[]}`)
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
}

func TestSnapshotAPIReportsInternalError(t *testing.T) {
	const source = "snapshot-api-test-internal"
	metrics.Reset()
	handler := NewSnapshotAPIHandler(&fakeApplier{err: errors.New("boom")}, source)

	response := doRequest(t, handler, http.MethodPost, `{"version":1,"endpoints":[]}`)
	require.Equal(t, http.StatusInternalServerError, response.Code)
}

func TestSnapshotAPIMetricsSeriesInitializedAtZero(t *testing.T) {
	const source = "snapshot-api-test-init"

	NewSnapshotAPIHandler(&fakeApplier{}, source)
	require.Zero(t, promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotAppliedTotal.WithLabelValues(source)))
	for _, reason := range []string{metrics.SnapshotRejectionMalformed, metrics.SnapshotRejectionVersion, metrics.SnapshotRejectionTooLarge} {
		require.Zero(t, promtestutil.ToFloat64(metrics.LlmdDataLayerSnapshotRejectedTotal.WithLabelValues(source, reason)), reason)
	}
}

func TestSnapshotAPIAppliesSnapshotFromRealSource(t *testing.T) {
	const source = "snapshot-api-test-integration"

	p, err := sourcesnapshot.Factory(sourcesnapshot.PluginType, nil, nil)
	require.NoError(t, err)
	src, ok := p.(*sourcesnapshot.SnapshotSource)
	require.True(t, ok)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	notifier := &recordingNotifier{}
	errCh := make(chan error, 1)
	go func() { errCh <- src.Start(ctx, notifier) }()
	defer func() {
		cancel()
		<-errCh
	}()

	// Wait for Start to bind its notifier; a version rejection proves the
	// apply path is reachable and applies nothing.
	require.Eventually(t, func() bool {
		_, applyErr := src.ApplySnapshot(t.Context(), []byte(`{"version":2}`))
		var rejection *sourcesnapshot.Rejection
		return errors.As(applyErr, &rejection)
	}, 5*time.Second, time.Millisecond)

	handler := NewSnapshotAPIHandler(src, source)

	response := doRequest(t, handler, http.MethodPost, `{"version":1,"endpoints":[{"namespace":"ns","name":"a","address":"10.0.0.1","port":"8000"}]}`)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, []string{"upsert:ns/a"}, notifier.snapshot())

	response = doRequest(t, handler, http.MethodPost, `{"version":1,"endpoints":[{"namespace":"ns","name":"a","address":"10.0.0.1","port":"8000","phase":"Warmup"}]}`)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Equal(t, []string{"upsert:ns/a"}, notifier.snapshot())
}
