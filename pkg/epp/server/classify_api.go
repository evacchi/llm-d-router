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
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"sigs.k8s.io/controller-runtime/pkg/log"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	"github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	fwkrequest "github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/handlers"
	"github.com/llm-d/llm-d-router/pkg/epp/metadata"
	"github.com/llm-d/llm-d-router/pkg/epp/util/request"
)

// ClassifyAPIPath is the prefix of the classify API. The inference path
// follows it: /v1/classify/v1/chat/completions. Registered only when
// --enable-classify-api is set.
const ClassifyAPIPath = "/v1/classify"

// trackParam is the query parameter that asks for an outcome ID.
const trackParam = "track"

// headerValueSeparator joins repeated header lines into one value.
const headerValueSeparator = ","

// requestClassifier is the part of the Director the classify API uses.
type requestClassifier interface {
	ClassifyRequest(ctx context.Context, reqCtx *handlers.RequestContext, body *fwkrequest.InferenceRequestBody) (*fwksched.SchedulingResult, error)
	ClassifyTracked(ctx context.Context, reqCtx *handlers.RequestContext, body *fwkrequest.InferenceRequestBody) (*fwksched.SchedulingResult, error)
}

type classifyAPIResponse struct {
	TargetModel    string                        `json:"targetModel"`
	PrimaryProfile string                        `json:"primaryProfile"`
	PrefillProfile string                        `json:"prefillProfile,omitempty"`
	Profiles       map[string]classifyAPIProfile `json:"profiles"`
	// OutcomeID is set only for a tracked request.
	OutcomeID string `json:"outcomeId,omitempty"`
}

type classifyAPIProfile struct {
	Endpoints []classifyAPIEndpoint `json:"endpoints"`
}

type classifyAPIEndpoint struct {
	endpointsAPIEntry
	Score *float64 `json:"score,omitempty"`
}

// NewClassifyAPIHandler returns a POST-only handler that answers which
// endpoints the scheduler picks for an inference request, without forwarding
// it. It tracks the request only when trackParam is true. maxBodySize of 0 means unlimited, matching
// Options.MaxRequestBodySize. Until ready reports true it answers 503, so
// clients never read a not-yet-populated datastore as an empty pool.
func NewClassifyAPIHandler(classifier requestClassifier, parsers *handlers.ParserRegistry, maxBodySize int, ready func() bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !ready() {
			http.Error(w, "endpoint discovery has not completed its initial sync", http.StatusServiceUnavailable)
			return
		}

		headers, ok := classifyHeaders(r)
		if !ok {
			http.Error(w, "inference path is empty", http.StatusBadRequest)
			return
		}

		tracked, err := wantsOutcome(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		body, err := readClassifyBody(w, r, maxBodySize)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}

		parser, err := parsers.Resolve(fwkrequest.GetRequestPath(headers))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		parseResult, err := parser.ParseRequest(r.Context(), body, headers)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		logger := log.FromContext(r.Context())
		reqCtx := &handlers.RequestContext{
			RequestReceivedTimestamp: time.Now(),
			RequestSize:              len(body),
			Parser:                   parser,
			Request: &handlers.Request{
				ID:       uuid.NewString(),
				Headers:  headers,
				RawBody:  body,
				Metadata: map[string]any{},
			},
			Response: &handlers.Response{Headers: map[string]string{}},
		}
		reqCtx.ObjectiveKey, _ = metadata.GetLowerCaseHeaderValue(headers, metadata.ObjectiveKey)
		reqCtx.TargetModelName, _ = metadata.GetLowerCaseHeaderValue(headers, metadata.ModelNameRewriteKey)

		classify := classifier.ClassifyRequest
		if tracked {
			classify = classifier.ClassifyTracked
		}
		result, err := classify(r.Context(), reqCtx, parseResult.Body)
		if err != nil {
			writeClassifyError(w, err)
			return
		}

		primaryEndpoint := ""
		if ep := result.PrimaryEndpoint(); ep != nil {
			if md := ep.GetMetadata(); md != nil {
				primaryEndpoint = net.JoinHostPort(md.Address, md.Port)
			}
		}
		logger.V(logging.DEFAULT).Info("EPP classified request", "requestID", reqCtx.Request.ID, "primaryEndpoint", primaryEndpoint)

		resp := newClassifyResponse(result, reqCtx.TargetModelName)
		if tracked {
			resp.OutcomeID = reqCtx.Request.ID
		}
		if err := writeJSON(w, http.StatusOK, resp); err != nil {
			http.Error(w, fmt.Sprintf("failed to encode classify response: %v", err), http.StatusInternalServerError)
		}
	})
}

// wantsOutcome reports whether the caller asked for an outcome ID.
func wantsOutcome(r *http.Request) (bool, error) {
	value := r.URL.Query().Get(trackParam)
	if value == "" {
		return false, nil
	}
	tracked, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("query parameter %q must be true or false", trackParam)
	}
	return tracked, nil
}

// classifyHeaders builds the request headers the Director expects. It reports
// false when the classification targets no path.
func classifyHeaders(r *http.Request) (map[string]string, bool) {
	headers := make(map[string]string, len(r.Header)+2)
	for key, values := range r.Header {
		key = strings.ToLower(key)
		if request.InternalRoutingHeaders.Has(key) {
			continue
		}
		if key == "authorization" {
			continue
		}
		headers[key] = strings.Join(values, headerValueSeparator)
	}

	path := strings.TrimPrefix(r.URL.Path, ClassifyAPIPath)
	if path == "" {
		return nil, false
	}
	headers[":path"] = path
	headers[":method"] = http.MethodPost
	return headers, true
}

// readClassifyBody reads the request body, bounding it at maxBodySize when
// maxBodySize is positive.
func readClassifyBody(w http.ResponseWriter, r *http.Request, maxBodySize int) ([]byte, error) {
	reader := io.Reader(r.Body)
	if maxBodySize > 0 {
		reader = http.MaxBytesReader(w, r.Body, int64(maxBodySize))
	}
	return io.ReadAll(reader)
}

// newClassifyResponse builds the response body from the scheduling result.
// The endpoints of each profile keep the scheduler's order: the first entry
// is the pick, the rest are fallbacks. A profile whose result is nil or has
// no target endpoints is omitted.
func newClassifyResponse(result *fwksched.SchedulingResult, targetModel string) *classifyAPIResponse {
	resp := &classifyAPIResponse{
		TargetModel:    targetModel,
		PrimaryProfile: result.PrimaryProfileName,
		PrefillProfile: result.PrefillProfileName,
		Profiles:       make(map[string]classifyAPIProfile, len(result.ProfileResults)),
	}
	for name, profile := range result.ProfileResults {
		if profile == nil || len(profile.TargetEndpoints) == 0 {
			continue
		}
		scores := make(map[fwkdl.ID]float64, len(profile.ScoredCandidates))
		for _, scored := range profile.ScoredCandidates {
			if md := scored.GetMetadata(); md != nil {
				scores[md.ID] = scored.Score
			}
		}
		out := classifyAPIProfile{Endpoints: make([]classifyAPIEndpoint, 0, len(profile.TargetEndpoints))}
		for _, ep := range profile.TargetEndpoints {
			md := ep.GetMetadata()
			if md == nil {
				continue
			}
			entry := classifyAPIEndpoint{endpointsAPIEntry: newEndpointsAPIEntry(md)}
			if score, ok := scores[md.ID]; ok {
				entryScore := score
				entry.Score = &entryScore
			}
			out.Endpoints = append(out.Endpoints, entry)
		}
		resp.Profiles[name] = out
	}
	return resp
}

// writeClassifyError answers with a plain-text body. An errcommon.Error
// copies its headers onto the response first.
func writeClassifyError(w http.ResponseWriter, err error) {
	var classifyErr errcommon.Error
	if errors.As(err, &classifyErr) {
		for key, value := range classifyErr.Headers {
			w.Header().Set(key, value)
		}
		status, ok := errcommon.HTTPStatus(classifyErr)
		if !ok {
			status = http.StatusInternalServerError
		}
		http.Error(w, err.Error(), status)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}
