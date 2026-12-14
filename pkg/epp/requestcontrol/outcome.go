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
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"sigs.k8s.io/controller-runtime/pkg/log"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	fwkrequest "github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkrh "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/requesthandling"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/handlers"
)

const (
	// outcomeTTL is how long a tracked classification waits for its outcome.
	outcomeTTL = 2 * time.Minute
	// outcomeSweepInterval is how often expired entries are released.
	outcomeSweepInterval = 10 * time.Second
	// maxTrackedOutcomes and maxTrackedTokenBytes bound the tracked
	// classifications; the oldest make room. Token IDs are the only part of a
	// tracked request that grows with the prompt.
	maxTrackedOutcomes   = 4096
	maxTrackedTokenBytes = 64 << 20
	// tokenIDBytes is the size of one token ID in memory.
	tokenIDBytes = 4
)

// Outcome is how a tracked classification ended. Namespace, Name and Rank
// name the endpoint used, as the classify API lists it.
type Outcome struct {
	ID        string
	Namespace string
	Name      string
	Rank      int
	Status    int
}

// served reports whether md is the endpoint the outcome names.
func (o Outcome) served(md *fwkdl.EndpointMetadata) bool {
	return md != nil && md.ID.Namespace == o.Namespace && md.Name == o.Name && md.RankIndex == o.Rank
}

// outcomeTracker holds classified requests until their outcome is reported.
//
//	add ---> claim                   reported, the caller runs the hooks
//	    \--> expiry, cap, shutdown   released
type outcomeTracker struct {
	entries *ttlcache.Cache[string, *fwksched.InferenceRequest]
	release func(ctx context.Context, request *fwksched.InferenceRequest)

	// mu keeps add from storing an entry after drain emptied the tracker.
	mu     sync.Mutex
	closed bool
}

func newOutcomeTracker(ttl time.Duration, release func(context.Context, *fwksched.InferenceRequest)) *outcomeTracker {
	t := &outcomeTracker{
		entries: ttlcache.New(
			ttlcache.WithTTL[string, *fwksched.InferenceRequest](ttl),
			ttlcache.WithCapacity[string, *fwksched.InferenceRequest](maxTrackedOutcomes),
			ttlcache.WithMaxCost(maxTrackedTokenBytes, func(item ttlcache.CostItem[string, *fwksched.InferenceRequest]) uint64 {
				return uint64(item.Value.Body.TokenizedRequest.TokenCount()) * tokenIDBytes //#nosec G115 -- a count is never negative
			}),
		),
		release: release,
	}
	t.entries.OnEviction(func(ctx context.Context, reason ttlcache.EvictionReason, item *ttlcache.Item[string, *fwksched.InferenceRequest]) {
		// A claimed entry belongs to its claimer.
		if reason != ttlcache.EvictionReasonDeleted {
			release(ctx, item.Value())
		}
	})
	return t
}

// add tracks request under its ID. It reports false after shutdown.
func (t *outcomeTracker) add(request *fwksched.InferenceRequest) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.entries.Set(request.RequestID, request, ttlcache.DefaultTTL)
	return true
}

// claim removes and returns the request tracked under id. Only one caller
// gets it.
func (t *outcomeTracker) claim(id string) (*fwksched.InferenceRequest, bool) {
	item, ok := t.entries.GetAndDelete(id)
	if !ok {
		return nil, false
	}
	return item.Value(), true
}

// run releases expired entries until ctx is done, then every entry left.
func (t *outcomeTracker) run(ctx context.Context) {
	ticker := time.NewTicker(outcomeSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.drain(context.WithoutCancel(ctx))
			return
		case <-ticker.C:
			t.entries.DeleteExpired()
		}
	}
}

func (t *outcomeTracker) drain(ctx context.Context) {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()

	t.entries.DeleteExpired()
	for _, id := range t.entries.Keys() {
		if request, ok := t.claim(id); ok {
			t.release(ctx, request)
		}
	}
}

// EnableOutcomes lets ClassifyTracked keep requests until ctx is done.
// stateStaleness is the age at which plugin state is reaped. IDs expire well
// before it, because PreRequest reads that state. Must be called before the
// Director serves traffic.
func (d *Director) EnableOutcomes(ctx context.Context, stateStaleness time.Duration) {
	d.outcomes = newOutcomeTracker(min(outcomeTTL, stateStaleness/2), d.releaseProducerState)
	go d.outcomes.run(ctx)
}

// ClassifyTracked is ClassifyRequest for a caller that reports the outcome
// through ReportOutcome under the request's ID. EnableOutcomes must have been
// called.
func (d *Director) ClassifyTracked(ctx context.Context, reqCtx *handlers.RequestContext, body *fwkrequest.InferenceRequestBody) (*fwksched.SchedulingResult, error) {
	if _, err := d.handleRequest(ctx, reqCtx, body, dispatchTrack); err != nil {
		return nil, err
	}

	request := reqCtx.SchedulingRequest
	result := request.SchedulingResult
	// The body is not forwarded, so plugins need only its token IDs.
	request.Body = request.Body.ResponsePhaseView()
	if !d.outcomes.add(request) {
		d.releaseProducerState(ctx, request)
		return nil, errcommon.Error{Code: errcommon.ServiceUnavailable, Msg: "shutting down, the request cannot be tracked"}
	}
	return result, nil
}

// ReportOutcome ends a tracked classification. A 2xx status stores the request
// against the reported endpoint. With any other status the model server did not
// run the prompt, or may not have, so nothing is stored.
func (d *Director) ReportOutcome(ctx context.Context, outcome Outcome) error {
	// Checked before the claim, so that a refused report leaves the ID usable.
	known := d.datastore.PodList(func(ep fwkdl.Endpoint) bool { return outcome.served(ep.GetMetadata()) })
	if len(known) == 0 {
		return errcommon.Error{Code: errcommon.BadRequest, Msg: fmt.Sprintf("unknown endpoint %s/%s rank %d", outcome.Namespace, outcome.Name, outcome.Rank)}
	}

	request, ok := d.outcomes.claim(outcome.ID)
	if !ok {
		return errcommon.Error{Code: errcommon.NotFound, Msg: "outcome id is unknown, expired, or already reported"}
	}

	if outcome.Status < http.StatusOK || outcome.Status >= http.StatusMultipleChoices {
		d.releaseProducerState(ctx, request)
		return nil
	}

	endpoint := d.toSchedulerEndpoints(known[:1])[0]
	request.SchedulingResult = outcomeResult(request.SchedulingResult, outcome, endpoint)
	return d.storeOutcome(ctx, request, endpoint.GetMetadata(), outcome.Status)
}

// outcomeResult returns result with the reported endpoint as the only pick.
// Other profiles are dropped: the caller does not say whether it used them.
func outcomeResult(result *fwksched.SchedulingResult, outcome Outcome, endpoint fwksched.Endpoint) *fwksched.SchedulingResult {
	primary := &fwksched.ProfileRunResult{}
	if scheduled := result.ProfileResults[result.PrimaryProfileName]; scheduled != nil {
		primary.ScoredCandidates = scheduled.ScoredCandidates
	}

	// A scored candidate carries the attributes producers wrote for the request.
	for _, candidate := range primary.ScoredCandidates {
		if outcome.served(candidate.GetMetadata()) {
			endpoint = candidate.Endpoint
			break
		}
	}
	primary.TargetEndpoints = []fwksched.Endpoint{endpoint}

	return &fwksched.SchedulingResult{
		PrimaryProfileName: result.PrimaryProfileName,
		ProfileResults:     map[string]*fwksched.ProfileRunResult{result.PrimaryProfileName: primary},
	}
}

// storeOutcome runs the PreRequest plugins, then the end-of-response hooks,
// which release per-request state.
func (d *Director) storeOutcome(ctx context.Context, request *fwksched.InferenceRequest, target *fwkdl.EndpointMetadata, status int) error {
	err := d.runPreRequestPlugins(ctx, request, request.SchedulingResult)

	reqCtx := &handlers.RequestContext{
		Request: &handlers.Request{ID: request.RequestID},
		Response: &handlers.Response{Headers: map[string]string{
			reqcommon.PseudoHeaderStatus: strconv.Itoa(status),
		}},
		SchedulingRequest: request,
		TargetPod:         target,
		// The response started, but the EPP did not see it. Plugins then keep
		// what PreRequest stored and take no latency or usage from the call.
		ResponseBodyStarted: true,
		TerminationCause:    fwkrh.TerminationCauseNotObserved,
	}
	if err != nil {
		// Plugins undo PreRequest for a response that failed before it started.
		reqCtx.ResponseBodyStarted = false
		reqCtx.TerminationCause = fwkrh.TerminationCauseError
	}
	d.HandleResponseBody(ctx, reqCtx, true)

	if err != nil {
		d.releaseProducerState(ctx, request)
		log.FromContext(ctx).Error(err, "Failed to store outcome", "requestID", request.RequestID)
		return errcommon.Error{Code: errcommon.Internal, Msg: fmt.Sprintf("failed to store the outcome: %v", err)}
	}
	return nil
}
