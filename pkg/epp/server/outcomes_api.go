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
	"fmt"
	"net/http"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	"github.com/llm-d/llm-d-router/pkg/epp/requestcontrol"
)

// OutcomesAPIPath is the prefix of the outcomes API. The ID from a tracked
// classification follows it. Registered only when --enable-classify-api is
// set.
const OutcomesAPIPath = "/v1/outcomes/"

const (
	// maxOutcomeBodyBytes bounds the request body.
	maxOutcomeBodyBytes = 4 << 10
	// minHTTPStatus and maxHTTPStatus bound a valid HTTP status (RFC 9110).
	minHTTPStatus = 100
	maxHTTPStatus = 599
)

// outcomeReporter is the part of the Director the outcomes API uses.
type outcomeReporter interface {
	ReportOutcome(ctx context.Context, outcome requestcontrol.Outcome) error
}

type outcomesAPIRequest struct {
	Endpoint outcomesAPIEndpoint `json:"endpoint"`
	Status   int                 `json:"status"`
}

// outcomesAPIEndpoint names an endpoint the way endpointsAPIEntry does.
type outcomesAPIEndpoint struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Rank      int    `json:"rank"`
}

// NewOutcomesAPIHandler returns a POST-only handler that reports how a tracked
// classification ended. It answers 204 when the report is accepted.
func NewOutcomesAPIHandler(reporter outcomeReporter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		id := strings.TrimPrefix(r.URL.Path, OutcomesAPIPath)
		if id == "" {
			http.Error(w, "outcome id is empty", http.StatusBadRequest)
			return
		}

		var body outcomesAPIRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOutcomeBodyBytes)).Decode(&body); err != nil {
			status := http.StatusBadRequest
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, fmt.Sprintf("failed to read outcome: %v", err), status)
			return
		}
		if body.Endpoint.Name == "" {
			http.Error(w, "endpoint.name is empty", http.StatusBadRequest)
			return
		}
		if body.Status < minHTTPStatus || body.Status > maxHTTPStatus {
			http.Error(w, "status is not an HTTP status", http.StatusBadRequest)
			return
		}

		if err := reporter.ReportOutcome(r.Context(), requestcontrol.Outcome{
			ID:        id,
			Namespace: body.Endpoint.Namespace,
			Name:      body.Endpoint.Name,
			Rank:      body.Endpoint.Rank,
			Status:    body.Status,
		}); err != nil {
			writeClassifyError(w, err)
			return
		}

		log.FromContext(r.Context()).V(logging.DEFAULT).Info("EPP recorded outcome", "requestID", id,
			"namespace", body.Endpoint.Namespace, "name", body.Endpoint.Name, "status", body.Status)
		w.WriteHeader(http.StatusNoContent)
	})
}
