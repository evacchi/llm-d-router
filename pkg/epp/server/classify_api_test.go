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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/types"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	fwkrequest "github.com/llm-d/llm-d-router/pkg/epp/framework/common/request"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkrh "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/requesthandling"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/requesthandling/parsers/openai"
	"github.com/llm-d/llm-d-router/pkg/epp/handlers"
)

const classifyAPITestBody = `{"model":"meta-llama/Llama-3.1-8B-Instruct","messages":[{"role":"user","content":"hi"}]}`

var classifyAPITestModel = "meta-llama/Llama-3.1-8B-Instruct"

type fakeClassifier struct {
	result *fwksched.SchedulingResult
	err    error
	gotCtx *handlers.RequestContext
	// tracked is set by ClassifyTracked.
	tracked bool
}

func (f *fakeClassifier) ClassifyRequest(_ context.Context, reqCtx *handlers.RequestContext, body *fwkrequest.InferenceRequestBody) (*fwksched.SchedulingResult, error) {
	f.gotCtx = reqCtx
	return f.result, f.err
}

func (f *fakeClassifier) ClassifyTracked(ctx context.Context, reqCtx *handlers.RequestContext, body *fwkrequest.InferenceRequestBody) (*fwksched.SchedulingResult, error) {
	f.tracked = true
	return f.ClassifyRequest(ctx, reqCtx, body)
}

func classifyAPITestEndpoint(name, address, port string, labels map[string]string) fwksched.Endpoint {
	return fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:      types.NamespacedName{Name: name, Namespace: "default"},
		Name:    name,
		Address: address,
		Port:    port,
		Labels:  labels,
	}, nil, fwkdl.NewAttributes())
}

func classifyAPIParsers() *handlers.ParserRegistry {
	return handlers.NewParserRegistry([]fwkrh.Parser{openai.NewOpenAIParser()}, logr.Discard())
}

func newClassifyAPIRequest(target, body string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return req
}

func decodeClassifyAPIJSON(t *testing.T, body []byte) any {
	t.Helper()
	var got any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode body %q: %v", body, err)
	}
	return got
}

func TestClassifyAPI_POST(t *testing.T) {
	appLabels := map[string]string{"app": "vllm"}
	epA := classifyAPITestEndpoint("pod-a", "10.0.0.1", "8000", appLabels)
	epB := classifyAPITestEndpoint("pod-b", "10.0.0.2", "8000", appLabels)

	tests := []struct {
		name      string
		target    string
		result    *fwksched.SchedulingResult
		want      string
		verifyCtx bool
	}{
		{
			name:   "single_profile",
			target: "/v1/classify/v1/chat/completions",
			result: &fwksched.SchedulingResult{
				PrimaryProfileName: "default",
				ProfileResults: map[string]*fwksched.ProfileRunResult{
					"default": {
						TargetEndpoints:  []fwksched.Endpoint{epA},
						ScoredCandidates: []fwksched.ScoredEndpoint{{Endpoint: epA, Score: 0.82}},
					},
				},
			},
			want: `{
				"targetModel": "meta-llama/Llama-3.1-8B-Instruct",
				"primaryProfile": "default",
				"profiles": {
					"default": {
						"endpoints": [
							{
								"name": "pod-a",
								"namespace": "default",
								"address": "10.0.0.1",
								"port": "8000",
								"rank": 0,
								"labels": {"app": "vllm"},
								"score": 0.82
							}
						]
					}
				}
			}`,
			verifyCtx: true,
		},
		{
			name:   "fallback_order",
			target: "/v1/classify/v1/chat/completions",
			result: &fwksched.SchedulingResult{
				PrimaryProfileName: "default",
				ProfileResults: map[string]*fwksched.ProfileRunResult{
					"default": {
						TargetEndpoints: []fwksched.Endpoint{epB, epA},
					},
				},
			},
			want: `{
				"targetModel": "meta-llama/Llama-3.1-8B-Instruct",
				"primaryProfile": "default",
				"profiles": {
					"default": {
						"endpoints": [
							{
								"name": "pod-b",
								"namespace": "default",
								"address": "10.0.0.2",
								"port": "8000",
								"rank": 0,
								"labels": {"app": "vllm"}
							},
							{
								"name": "pod-a",
								"namespace": "default",
								"address": "10.0.0.1",
								"port": "8000",
								"rank": 0,
								"labels": {"app": "vllm"}
							}
						]
					}
				}
			}`,
		},
		{
			name:   "prefill_profile",
			target: "/v1/classify/v1/chat/completions",
			result: &fwksched.SchedulingResult{
				PrimaryProfileName: "default",
				PrefillProfileName: "prefill",
				ProfileResults: map[string]*fwksched.ProfileRunResult{
					"default": {TargetEndpoints: []fwksched.Endpoint{epA}},
					"prefill": {TargetEndpoints: []fwksched.Endpoint{epB}},
				},
			},
			want: `{
				"targetModel": "meta-llama/Llama-3.1-8B-Instruct",
				"primaryProfile": "default",
				"prefillProfile": "prefill",
				"profiles": {
					"prefill": {
						"endpoints": [
							{
								"name": "pod-b",
								"namespace": "default",
								"address": "10.0.0.2",
								"port": "8000",
								"rank": 0,
								"labels": {"app": "vllm"}
							}
						]
					},
					"default": {
						"endpoints": [
							{
								"name": "pod-a",
								"namespace": "default",
								"address": "10.0.0.1",
								"port": "8000",
								"rank": 0,
								"labels": {"app": "vllm"}
							}
						]
					}
				}
			}`,
		},
		{
			name:   "no_scores",
			target: "/v1/classify/v1/chat/completions",
			result: &fwksched.SchedulingResult{
				PrimaryProfileName: "default",
				ProfileResults: map[string]*fwksched.ProfileRunResult{
					"default": {
						TargetEndpoints: []fwksched.Endpoint{epA},
					},
				},
			},
			want: `{
				"targetModel": "meta-llama/Llama-3.1-8B-Instruct",
				"primaryProfile": "default",
				"profiles": {
					"default": {
						"endpoints": [
							{
								"name": "pod-a",
								"namespace": "default",
								"address": "10.0.0.1",
								"port": "8000",
								"rank": 0,
								"labels": {"app": "vllm"}
							}
						]
					}
				}
			}`,
		},
		{
			name:   "nil_profile_omitted",
			target: "/v1/classify/v1/chat/completions",
			result: &fwksched.SchedulingResult{
				PrimaryProfileName: "default",
				ProfileResults: map[string]*fwksched.ProfileRunResult{
					"broken":  nil,
					"empty":   {TargetEndpoints: nil},
					"default": {TargetEndpoints: []fwksched.Endpoint{epA}},
				},
			},
			want: `{
				"targetModel": "meta-llama/Llama-3.1-8B-Instruct",
				"primaryProfile": "default",
				"profiles": {
					"default": {
						"endpoints": [
							{
								"name": "pod-a",
								"namespace": "default",
								"address": "10.0.0.1",
								"port": "8000",
								"rank": 0,
								"labels": {"app": "vllm"}
							}
						]
					}
				}
			}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			classifier := &fakeClassifier{result: tc.result}
			headers := map[string]string{
				"x-llm-d-model-name-rewrite": classifyAPITestModel,
				"x-custom-header":            "value",
				"Authorization":              "Bearer admin-token",
			}

			req := newClassifyAPIRequest(tc.target, classifyAPITestBody, headers)
			rec := httptest.NewRecorder()
			NewClassifyAPIHandler(classifier, classifyAPIParsers(), 0, func() bool { return true }).ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want %q", ct, "application/json")
			}
			if diff := cmp.Diff(decodeClassifyAPIJSON(t, []byte(tc.want)), decodeClassifyAPIJSON(t, rec.Body.Bytes())); diff != "" {
				t.Errorf("response mismatch (-want +got):\n%s", diff)
			}
			if tc.verifyCtx {
				if classifier.gotCtx == nil {
					t.Fatal("classifier did not record a request context")
				}
				gotHeaders := classifier.gotCtx.Request.Headers
				if got := gotHeaders[":path"]; got != "/v1/chat/completions" {
					t.Errorf(":path = %q, want %q", got, "/v1/chat/completions")
				}
				if _, present := gotHeaders["authorization"]; present {
					t.Error("authorization must not reach the Director")
				}
				if got := gotHeaders["x-custom-header"]; got != "value" {
					t.Errorf("x-custom-header = %q, want %q", got, "value")
				}
			}
		})
	}
}

func TestClassifyAPI_Errors(t *testing.T) {
	newEndpointsError := errcommon.Error{
		Code:    errcommon.ServiceUnavailable,
		Msg:     "no pods available in datastore",
		Headers: map[string]string{"x-test-header": "kept"},
	}

	tests := []struct {
		name        string
		target      string
		ready       bool
		maxBodySize int
		classifier  *fakeClassifier
		body        string
		wantStatus  int
		wantHeader  string
	}{
		{name: "not_ready", target: "/v1/classify/v1/chat/completions", ready: false, wantStatus: http.StatusServiceUnavailable},
		{name: "empty_path", target: "/v1/classify", ready: true, wantStatus: http.StatusBadRequest},
		{name: "malformed_body", target: "/v1/classify/v1/chat/completions", ready: true, classifier: &fakeClassifier{}, body: "{invalid", wantStatus: http.StatusBadRequest},
		{name: "body_too_large", target: "/v1/classify/v1/chat/completions", ready: true, maxBodySize: 4, classifier: &fakeClassifier{}, body: classifyAPITestBody, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "no_endpoints", target: "/v1/classify/v1/chat/completions", ready: true, classifier: &fakeClassifier{err: newEndpointsError}, body: classifyAPITestBody, wantStatus: http.StatusServiceUnavailable, wantHeader: "x-test-header"},
		{name: "untyped_error", target: "/v1/classify/v1/chat/completions", ready: true, classifier: &fakeClassifier{err: errors.New("boom")}, body: classifyAPITestBody, wantStatus: http.StatusInternalServerError},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body == "" && tc.classifier == nil {
				body = classifyAPITestBody
			}
			classifier := tc.classifier
			if classifier == nil {
				classifier = &fakeClassifier{}
			}
			req := newClassifyAPIRequest(tc.target, body, nil)
			rec := httptest.NewRecorder()
			NewClassifyAPIHandler(classifier, classifyAPIParsers(), tc.maxBodySize, func() bool { return tc.ready }).ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantHeader != "" && rec.Header().Get(tc.wantHeader) != "kept" {
				t.Errorf("%s = %q, want %q", tc.wantHeader, rec.Header().Get(tc.wantHeader), "kept")
			}
		})
	}
}

func TestClassifyAPI_RejectsNonPOST(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/v1/classify/v1/chat/completions", nil)
			rec := httptest.NewRecorder()
			NewClassifyAPIHandler(&fakeClassifier{}, classifyAPIParsers(), 0, func() bool { return true }).ServeHTTP(rec, req)

			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
			}
			if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
				t.Errorf("Allow = %q, want %q", allow, http.MethodPost)
			}
		})
	}
}
