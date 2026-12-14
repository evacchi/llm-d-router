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

package epp

import (
	"fmt"
	"testing"

	envoyTypePb "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"

	errcommon "github.com/llm-d/llm-d-router/pkg/common/error"
	reqcommon "github.com/llm-d/llm-d-router/pkg/common/request"
	"github.com/llm-d/llm-d-router/pkg/common/routing"
)

// TestAllowedEndpoints covers the header on the ext_proc path.
func TestAllowedEndpoints(t *testing.T) {
	h := setupPDHarness(t, fmt.Sprintf(pinConfigBase, "  - type: allowed-endpoints-screener"))

	// pod-1 is one of the two equal prefill pods; pod-9 does not exist.
	const repeats = 5
	for range repeats {
		routed := sendRoutedRequest(t, h, map[string]string{
			reqcommon.EPPProfileHeaderKey:  prefillProfile,
			routing.AllowedEndpointsHeader: h.Namespace + "/pod-9, " + h.Namespace + "/pod-1",
		})
		require.Equal(t, pinPrefillEndpoints[1], routed)
	}

	const requestID = "allowed-endpoints-none"
	responses := streamRequests(t, h, newRoutedRequest(map[string]string{
		reqcommon.EPPProfileHeaderKey:  prefillProfile,
		routing.AllowedEndpointsHeader: "",
		reqcommon.RequestIDHeaderKey:   requestID,
	}), 1)
	want := ExpectRejectWithDropReason(envoyTypePb.StatusCode_ServiceUnavailable,
		reqcommon.WithRequestID("screeners eliminated all endpoint candidates", requestID), errcommon.RequestDroppedReasonNoEndpoints)
	if diff := cmp.Diff(want, responses, protocmp.Transform()); diff != "" {
		t.Fatalf("an empty list must reject the request (-want +got):\n%s", diff)
	}
}
