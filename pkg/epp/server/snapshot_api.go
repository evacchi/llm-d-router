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
	"encoding/json"
	"errors"
	"io"
	"net/http"

	sourcesnapshot "github.com/llm-d/llm-d-router/pkg/epp/framework/plugins/datalayer/source/snapshot"
	"github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

// SnapshotAPIPath serves pushed endpoint-and-metrics snapshots.
const SnapshotAPIPath = "/v1/snapshots"

// maxSnapshotBytes caps a snapshot body at 8 MiB, the same cap the HTTP
// metrics source applies to scrape responses.
const maxSnapshotBytes = 8 << 20

// NewSnapshotAPIHandler returns a POST-only handler that applies pushed
// snapshots to the snapshot-source plugin given as applier. source labels the
// snapshot metrics; a request never reaches the Kubernetes API. Access
// control is the surrounding metrics/admin server's: the Kubernetes-mode
// metrics server applies its authentication and authorization filters, so
// callers need POST /v1/snapshots granted by RBAC, and deployments whose
// metrics server has no authentication filters keep the path reachable on
// that port only, behind the deployment's network policy.
//
// The handler registers the snapshot metric series for source at zero, so the
// counters exist before the first snapshot arrives.
func NewSnapshotAPIHandler(applier sourcesnapshot.Applier, source string) http.Handler {
	metrics.InitSnapshotMetrics(source)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSnapshotBytes))
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				metrics.RecordSnapshotRejected(source, metrics.SnapshotRejectionTooLarge)
				http.Error(w, "snapshot body too large", http.StatusRequestEntityTooLarge)
				return
			}
			metrics.RecordSnapshotRejected(source, metrics.SnapshotRejectionMalformed)
			http.Error(w, "failed to read snapshot body", http.StatusBadRequest)
			return
		}
		result, err := applier.ApplySnapshot(r.Context(), body)
		if err != nil {
			var rejection *sourcesnapshot.Rejection
			switch {
			case errors.As(err, &rejection):
				metrics.RecordSnapshotRejected(source, rejection.Reason)
				http.Error(w, rejection.Err.Error(), http.StatusBadRequest)
			case errors.Is(err, sourcesnapshot.ErrNotStarted):
				http.Error(w, "snapshot source has not started", http.StatusServiceUnavailable)
			default:
				http.Error(w, "failed to apply snapshot", http.StatusInternalServerError)
			}
			return
		}
		metrics.RecordSnapshotApplied(source)
		payload, err := json.Marshal(result)
		if err != nil {
			http.Error(w, "failed to encode snapshot result", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	})
}
