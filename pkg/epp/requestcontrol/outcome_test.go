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

package requestcontrol

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	"github.com/llm-d/llm-d-router/pkg/epp/datalayer"
	fwkrequest "github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwkrh "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/requesthandling"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	attrprefix "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/attribute/prefix"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/requesthandling/dataproducer/approximateprefix"
	approxprefixconstants "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/requesthandling/dataproducer/approximateprefix/constants"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/requesthandling/dataproducer/inflightload"
	testutils "github.com/llm-d/llm-d-router/test/utils"
)

const (
	outcomeTestPrimary = "default"
	outcomeTestPrefill = "prefill"
	outcomeTestTokens  = 4096
)

var (
	outcomeTestWest = types.NamespacedName{Namespace: "west", Name: "pool-a"}
	outcomeTestEast = types.NamespacedName{Namespace: "east", Name: "pool-a"}
)

// firstEndpointScheduler picks the first candidate for both profiles and
// reports the prefix blocks matched per endpoint.
type firstEndpointScheduler struct {
	matched map[types.NamespacedName]int
	// scored lists every candidate, as a profile with scorers does.
	scored []fwksched.ScoredEndpoint
	score  bool
}

func (s *firstEndpointScheduler) Schedule(_ context.Context, _ *fwksched.InferenceRequest, endpoints []fwksched.Endpoint) (*fwksched.SchedulingResult, error) {
	s.matched = map[types.NamespacedName]int{}
	for _, ep := range endpoints {
		if info, ok := fwkdl.ReadAttribute[*attrprefix.PrefixCacheMatchInfo](ep, attrprefix.PrefixCacheMatchInfoDataKey); ok {
			s.matched[ep.GetMetadata().ID] = info.MatchBlocks()
		}
		if s.score {
			s.scored = append(s.scored, fwksched.ScoredEndpoint{Endpoint: ep})
		}
	}
	return &fwksched.SchedulingResult{
		PrimaryProfileName: outcomeTestPrimary,
		PrefillProfileName: outcomeTestPrefill,
		ProfileResults: map[string]*fwksched.ProfileRunResult{
			outcomeTestPrimary: {TargetEndpoints: endpoints[:1], ScoredCandidates: s.scored},
			outcomeTestPrefill: {TargetEndpoints: endpoints[:1]},
		},
	}, nil
}

// outcomeRecorder records what a PreRequest and response plugin receive.
type outcomeRecorder struct {
	err      error
	request  *fwksched.InferenceRequest
	result   *fwksched.SchedulingResult
	response *fwkrh.Response
	target   *fwkdl.EndpointMetadata
}

func (*outcomeRecorder) TypedName() fwkplugin.TypedName {
	return fwkplugin.TypedName{Type: "outcome-recorder", Name: "outcome-recorder"}
}

func (r *outcomeRecorder) PreRequest(_ context.Context, request *fwksched.InferenceRequest, result *fwksched.SchedulingResult) error {
	r.request, r.result = request, result
	return r.err
}

func (r *outcomeRecorder) ResponseBody(_ context.Context, _ *fwksched.InferenceRequest, response *fwkrh.Response, target *fwkdl.EndpointMetadata) {
	r.response, r.target = response, target
}

func newOutcomeDirector(ctx context.Context, scheduler Scheduler, config *Config) *Director {
	ds := &mockDatastore{}
	for _, id := range []types.NamespacedName{outcomeTestWest, outcomeTestEast} {
		ds.pods = append(ds.pods, fwkdl.NewEndpoint(&fwkdl.EndpointMetadata{
			ID: id, Name: id.Name, Address: id.Namespace + ".example.com", Port: "443",
		}, fwkdl.NewMetrics()))
	}
	dir := NewDirectorWithConfig(ds, scheduler, &mockAdmissionController{}, NewDatastoreEndpointCandidates(ds), config, "test-pool")
	dir.EnableOutcomes(ctx, fwkplugin.DefaultStalenessThreshold)
	return dir
}

// classifyTracked tracks one classification of the same tokenized prompt.
func classifyTracked(t *testing.T, dir *Director, id string) {
	t.Helper()
	reqCtx, request := requestHandlingTestRequest(t, id)
	parsed, err := reqCtx.Parser.ParseRequest(t.Context(), request.RawBody, request.Headers)
	require.NoError(t, err)
	tokens := make([]uint32, outcomeTestTokens)
	for i := range tokens {
		tokens[i] = uint32(i)
	}
	parsed.Body.TokenizedRequest = fwkrequest.NewTokenizedRequest([][]uint32{tokens})
	_, err = dir.ClassifyTracked(t.Context(), reqCtx, parsed.Body)
	require.NoError(t, err)
}

func outcomeFor(id string, endpoint types.NamespacedName, status int) Outcome {
	return Outcome{ID: id, Namespace: endpoint.Namespace, Name: endpoint.Name, Status: status}
}

func requireOutcomeError(t *testing.T, err error, code string) {
	t.Helper()
	var typed errcommon.Error
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, code, typed.Code)
}

func TestReportOutcome_Prefix(t *testing.T) {
	tests := []struct {
		name   string
		status int
		stored bool
	}{
		{name: "success", status: http.StatusOK, stored: true},
		{name: "redirect", status: http.StatusFound},
		{name: "bad_request", status: http.StatusBadRequest},
		{name: "too_many_requests", status: http.StatusTooManyRequests},
		{name: "unavailable", status: http.StatusServiceUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handle := testutils.NewTestHandle(t.Context())
				prefixPlugin, err := approximateprefix.ApproxPrefixCacheFactory(approxprefixconstants.ApproxPrefixCachePluginType, nil, handle)
				require.NoError(t, err)
				loadPlugin, err := inflightload.InFlightLoadProducerFactory("load", nil, handle)
				require.NoError(t, err)
				load := loadPlugin.(*inflightload.InFlightLoadProducer)
				datalayer.RegisterScopeSpecs([]fwkplugin.Plugin{prefixPlugin, load})
				scheduler := &firstEndpointScheduler{}
				dir := newOutcomeDirector(t.Context(), scheduler, NewConfig().
					WithDataProducerPlugins(prefixPlugin.(fwkrh.DataProducer), load).
					WithPreRequestPlugins(prefixPlugin.(fwkrh.PreRequest), load).
					WithResponseStreamingPlugins(prefixPlugin.(fwkrh.ResponseBodyProcessor), load))

				classifyTracked(t, dir, "first")
				require.NoError(t, dir.ReportOutcome(t.Context(), outcomeFor("first", outcomeTestEast, tc.status)))

				// The producer indexes asynchronously in the bubble.
				synctest.Wait()
				classifyTracked(t, dir, "probe")
				assert.Equal(t, tc.stored, scheduler.matched[outcomeTestEast] > 0)
				assert.Zero(t, scheduler.matched[outcomeTestWest], "the pick was not used")
				for _, id := range []types.NamespacedName{outcomeTestWest, outcomeTestEast} {
					assert.Zero(t, load.GetRequests(id.String()), "requests in flight on %s", id)
					assert.Zero(t, load.GetTokens(id.String()), "tokens in flight on %s", id)
				}
			})
		})
	}
}

// TestReportOutcome_PluginInput checks that plugins see the reported endpoint
// only, a body without the payload, and an unobserved end of response.
func TestReportOutcome_PluginInput(t *testing.T) {
	recorder := &outcomeRecorder{}
	scheduler := &firstEndpointScheduler{score: true}
	dir := newOutcomeDirector(t.Context(), scheduler, NewConfig().
		WithPreRequestPlugins(recorder).WithResponseStreamingPlugins(recorder))

	classifyTracked(t, dir, "tracked")
	require.Nil(t, recorder.request, "PreRequest must wait for the outcome")
	require.NoError(t, dir.ReportOutcome(t.Context(), outcomeFor("tracked", outcomeTestEast, http.StatusOK)))

	assert.Equal(t, outcomeTestEast, recorder.result.PrimaryEndpoint().GetMetadata().ID)
	assert.Same(t, scheduler.scored[1].Endpoint, recorder.result.PrimaryEndpoint(), "must keep the attributes producers wrote")
	assert.Len(t, recorder.result.ProfileResults, 1)
	assert.Nil(t, recorder.result.PrefillProfile())
	assert.Equal(t, outcomeTestEast, recorder.target.ID)

	assert.Nil(t, recorder.request.Body.Payload)
	assert.Equal(t, outcomeTestTokens, recorder.request.Body.TokenizedRequest.TokenCount())

	assert.True(t, recorder.response.EndOfStream)
	assert.False(t, recorder.response.StartOfStream)
	assert.Equal(t, fwkrh.TerminationCauseNotObserved, recorder.response.TerminationCause)
	assert.Equal(t, strconv.Itoa(http.StatusOK), recorder.response.Headers[reqcommon.PseudoHeaderStatus])
}

func TestReportOutcome_PreRequestError(t *testing.T) {
	producer := newRequestStateProducer("state")
	recorder := &outcomeRecorder{err: errors.New("boom")}
	datalayer.RegisterScopeSpecs([]fwkplugin.Plugin{producer})
	dir := newOutcomeDirector(t.Context(), &firstEndpointScheduler{}, NewConfig().
		WithDataProducerPlugins(producer).WithPreRequestPlugins(recorder).WithResponseStreamingPlugins(recorder))

	classifyTracked(t, dir, "tracked")
	err := dir.ReportOutcome(t.Context(), outcomeFor("tracked", outcomeTestWest, http.StatusOK))

	requireOutcomeError(t, err, errcommon.Internal)
	assert.Equal(t, fwkrh.TerminationCauseError, recorder.response.TerminationCause)
	assert.True(t, recorder.response.StartOfStream, "plugins undo PreRequest only when no output was seen")
	assert.Empty(t, producer.heldIDs())
}

func TestReportOutcome_Refused(t *testing.T) {
	producer := newRequestStateProducer("state")
	datalayer.RegisterScopeSpecs([]fwkplugin.Plugin{producer})
	dir := newOutcomeDirector(t.Context(), &firstEndpointScheduler{}, NewConfig().
		WithDataProducerPlugins(producer).WithPreRequestPlugins(producer))
	classifyTracked(t, dir, "tracked")

	unknownEndpoint := types.NamespacedName{Namespace: "north", Name: "pool-a"}
	requireOutcomeError(t, dir.ReportOutcome(t.Context(), outcomeFor("tracked", unknownEndpoint, http.StatusOK)), errcommon.BadRequest)
	wrongRank := outcomeFor("tracked", outcomeTestWest, http.StatusOK)
	wrongRank.Rank = 1
	requireOutcomeError(t, dir.ReportOutcome(t.Context(), wrongRank), errcommon.BadRequest)
	requireOutcomeError(t, dir.ReportOutcome(t.Context(), outcomeFor("unknown", outcomeTestWest, http.StatusOK)), errcommon.NotFound)
	require.NotEmpty(t, producer.heldIDs(), "a refused report must leave the id usable")

	require.NoError(t, dir.ReportOutcome(t.Context(), outcomeFor("tracked", outcomeTestWest, http.StatusOK)))
	requireOutcomeError(t, dir.ReportOutcome(t.Context(), outcomeFor("tracked", outcomeTestWest, http.StatusOK)), errcommon.NotFound)
	released, abandoned := producer.counts()
	assert.Equal(t, 1, released)
	assert.Equal(t, 0, abandoned)
}

func TestReportOutcome_ConcurrentReports(t *testing.T) {
	producer := newRequestStateProducer("state")
	datalayer.RegisterScopeSpecs([]fwkplugin.Plugin{producer})
	dir := newOutcomeDirector(t.Context(), &firstEndpointScheduler{}, NewConfig().
		WithDataProducerPlugins(producer).WithPreRequestPlugins(producer))
	classifyTracked(t, dir, "tracked")

	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if dir.ReportOutcome(t.Context(), outcomeFor("tracked", outcomeTestWest, http.StatusOK)) == nil {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()

	assert.EqualValues(t, 1, accepted.Load())
	released, _ := producer.counts()
	assert.Equal(t, 1, released)
}

// TestOutcomes_ReleaseUnreported covers the two time-driven ways a tracked
// classification ends without a report.
func TestOutcomes_ReleaseUnreported(t *testing.T) {
	tests := []struct {
		name    string
		wait    time.Duration
		stop    bool
		wantErr string
	}{
		{name: "expired", wait: outcomeTTL + outcomeSweepInterval + time.Second, wantErr: errcommon.NotFound},
		{name: "shutdown", stop: true, wantErr: errcommon.NotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				producer := newRequestStateProducer("state")
				datalayer.RegisterScopeSpecs([]fwkplugin.Plugin{producer})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				dir := newOutcomeDirector(ctx, &firstEndpointScheduler{}, NewConfig().WithDataProducerPlugins(producer))
				classifyTracked(t, dir, "tracked")
				require.Len(t, producer.heldIDs(), 1)

				if tc.stop {
					cancel()
				}
				time.Sleep(tc.wait)
				synctest.Wait()

				_, abandoned := producer.counts()
				assert.Equal(t, 1, abandoned)
				assert.Empty(t, producer.heldIDs())
				requireOutcomeError(t, dir.ReportOutcome(t.Context(), outcomeFor("tracked", outcomeTestWest, http.StatusOK)), tc.wantErr)
			})
		})
	}
}

func TestClassifyTracked_AfterShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		producer := newRequestStateProducer("state")
		datalayer.RegisterScopeSpecs([]fwkplugin.Plugin{producer})
		ctx, cancel := context.WithCancel(t.Context())
		dir := newOutcomeDirector(ctx, &firstEndpointScheduler{}, NewConfig().WithDataProducerPlugins(producer))
		cancel()
		synctest.Wait()

		reqCtx, request := requestHandlingTestRequest(t, "late")
		parsed, err := reqCtx.Parser.ParseRequest(t.Context(), request.RawBody, request.Headers)
		require.NoError(t, err)
		_, err = dir.ClassifyTracked(t.Context(), reqCtx, parsed.Body)

		requireOutcomeError(t, err, errcommon.ServiceUnavailable)
		assert.Empty(t, producer.heldIDs())
	})
}

func TestOutcomeTracker_Caps(t *testing.T) {
	tokens := fwkrequest.NewTokenizedRequest([][]uint32{make([]uint32, maxTrackedTokenBytes/tokenIDBytes/4)})
	tests := []struct {
		name string
		body *fwkrequest.InferenceRequestBody
		fits int
	}{
		{name: "count", body: &fwkrequest.InferenceRequestBody{}, fits: maxTrackedOutcomes},
		{name: "token_bytes", body: &fwkrequest.InferenceRequestBody{TokenizedRequest: tokens}, fits: 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var released []string
				tracker := newOutcomeTracker(outcomeTTL, func(_ context.Context, request *fwksched.InferenceRequest) {
					released = append(released, request.RequestID)
				})
				for i := range tc.fits {
					require.True(t, tracker.add(&fwksched.InferenceRequest{RequestID: strconv.Itoa(i), Body: tc.body}))
				}
				synctest.Wait()
				require.Empty(t, released)

				require.True(t, tracker.add(&fwksched.InferenceRequest{RequestID: "last", Body: tc.body}))
				synctest.Wait()

				assert.Equal(t, []string{"0"}, released, "the oldest entry makes room")
				_, ok := tracker.claim("last")
				assert.True(t, ok)
			})
		})
	}
}

// TestEnableOutcomes_StaysWithinPluginState checks that ids expire before the
// plugin-state janitor can reap what PreRequest reads.
func TestEnableOutcomes_StaysWithinPluginState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const staleness = 10 * time.Second
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		dir := newOutcomeDirector(ctx, &firstEndpointScheduler{}, NewConfig())
		dir.EnableOutcomes(ctx, staleness)
		classifyTracked(t, dir, "tracked")

		time.Sleep(staleness/2 + time.Millisecond)

		requireOutcomeError(t, dir.ReportOutcome(t.Context(), outcomeFor("tracked", outcomeTestWest, http.StatusOK)), errcommon.NotFound)
	})
}
