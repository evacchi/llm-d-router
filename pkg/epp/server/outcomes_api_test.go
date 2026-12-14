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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/requestcontrol"
)

const outcomesAPITestBody = `{"endpoint":{"namespace":"west","name":"pool-a","rank":2},"status":200}`

type fakeOutcomeReporter struct {
	err error
	got []requestcontrol.Outcome
}

func (f *fakeOutcomeReporter) ReportOutcome(_ context.Context, outcome requestcontrol.Outcome) error {
	f.got = append(f.got, outcome)
	return f.err
}

func TestOutcomesAPI_POST(t *testing.T) {
	reporter := &fakeOutcomeReporter{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/outcomes/some-id", strings.NewReader(outcomesAPITestBody))
	NewOutcomesAPIHandler(reporter).ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusNoContent, rec.Body.String())
	}
	want := requestcontrol.Outcome{ID: "some-id", Namespace: "west", Name: "pool-a", Rank: 2, Status: 200}
	if len(reporter.got) != 1 || reporter.got[0] != want {
		t.Errorf("reported %+v, want [%+v]", reporter.got, want)
	}
}

func TestOutcomesAPI_Errors(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		target     string
		body       string
		err        error
		wantStatus int
	}{
		{name: "get", method: http.MethodGet, target: "/v1/outcomes/id", wantStatus: http.StatusMethodNotAllowed},
		{name: "empty_id", target: "/v1/outcomes/", wantStatus: http.StatusBadRequest},
		{name: "malformed_body", target: "/v1/outcomes/id", body: "{", wantStatus: http.StatusBadRequest},
		{name: "missing_endpoint", target: "/v1/outcomes/id", body: `{"status":200}`, wantStatus: http.StatusBadRequest},
		{name: "missing_status", target: "/v1/outcomes/id", body: `{"endpoint":{"name":"a"}}`, wantStatus: http.StatusBadRequest},
		{name: "status_too_high", target: "/v1/outcomes/id", body: `{"endpoint":{"name":"a"},"status":600}`, wantStatus: http.StatusBadRequest},
		{name: "body_too_large", target: "/v1/outcomes/id", body: `{"pad":"` + strings.Repeat("x", maxOutcomeBodyBytes) + `"}`, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "unknown_id", target: "/v1/outcomes/id", err: errcommon.Error{Code: errcommon.NotFound}, wantStatus: http.StatusNotFound},
		{name: "untyped_error", target: "/v1/outcomes/id", err: errors.New("boom"), wantStatus: http.StatusInternalServerError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			method, body := http.MethodPost, outcomesAPITestBody
			if tc.method != "" {
				method = tc.method
			}
			if tc.body != "" {
				body = tc.body
			}
			reporter := &fakeOutcomeReporter{err: tc.err}
			rec := httptest.NewRecorder()
			NewOutcomesAPIHandler(reporter).ServeHTTP(rec, httptest.NewRequest(method, tc.target, strings.NewReader(body)))

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.err == nil && len(reporter.got) != 0 {
				t.Errorf("reported %+v, want nothing", reporter.got)
			}
		})
	}
}

// TestClassifyAPI_Track checks that only ?track=true tracks the request and
// answers with an id.
func TestClassifyAPI_Track(t *testing.T) {
	tests := []struct {
		name        string
		query       string
		wantStatus  int
		wantTracked bool
	}{
		{name: "absent", wantStatus: http.StatusOK},
		{name: "false", query: "?track=false", wantStatus: http.StatusOK},
		{name: "true", query: "?track=true", wantStatus: http.StatusOK, wantTracked: true},
		{name: "invalid", query: "?track=maybe", wantStatus: http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			classifier := &fakeClassifier{result: &fwksched.SchedulingResult{}}
			rec := httptest.NewRecorder()
			req := newClassifyAPIRequest("/v1/classify/v1/chat/completions"+tc.query, classifyAPITestBody, nil)
			NewClassifyAPIHandler(classifier, classifyAPIParsers(), 0, func() bool { return true }).ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if classifier.tracked != tc.wantTracked {
				t.Errorf("tracked = %v, want %v", classifier.tracked, tc.wantTracked)
			}
			if rec.Code != http.StatusOK {
				return
			}
			got := decodeClassifyAPIJSON(t, rec.Body.Bytes()).(map[string]any)
			id, present := got["outcomeId"]
			if present != tc.wantTracked {
				t.Fatalf("outcomeId present = %v, want %v", present, tc.wantTracked)
			}
			if tc.wantTracked && id != classifier.gotCtx.Request.ID {
				t.Errorf("outcomeId = %v, want the request id %q", id, classifier.gotCtx.Request.ID)
			}
		})
	}
}
