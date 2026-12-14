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

package allowedendpoints

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/llm-d/llm-d-router/pkg/common/routing"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
)

func endpoint(namespace, name, idName string) fwksched.Endpoint {
	return fwksched.NewEndpoint(&fwkdl.EndpointMetadata{
		ID:   fwkdl.ID{Namespace: namespace, Name: idName},
		Name: name,
	}, nil, nil)
}

func TestScreen(t *testing.T) {
	t.Parallel()

	west := endpoint("west", "pool-a", "pool-a")
	north := endpoint("north", "pool-b", "pool-b")
	east := endpoint("east", "pool-a", "pool-a")
	podRank0 := endpoint("default", "pod", "pod-rank-0")
	podRank1 := endpoint("default", "pod", "pod-rank-1")
	noName := endpoint("", "", "")
	slashName := endpoint("west", "pool/c", "pool/c")
	noMetadata := fwksched.NewEndpoint(nil, nil, nil)
	all := []fwksched.Endpoint{west, north, east, podRank0, podRank1, noName, slashName, noMetadata}

	tests := []struct {
		name    string
		request *fwksched.InferenceRequest
		want    []fwksched.Endpoint
	}{
		{name: "nil_request_keeps_all", want: all},
		{name: "absent_header_keeps_all", request: &fwksched.InferenceRequest{}, want: all},
		{name: "one_entry", request: allowed("west/pool-a"), want: []fwksched.Endpoint{west}},
		{name: "several_entries", request: allowed("north/pool-b, west/pool-a"), want: []fwksched.Endpoint{west, north}},
		{name: "joined_header_lines", request: allowed("west/pool-a,north/pool-b"), want: []fwksched.Endpoint{west, north}},
		{name: "every_rank_of_a_pod", request: allowed("default/pod"), want: []fwksched.Endpoint{podRank0, podRank1}},
		{name: "unknown_entry_is_ignored", request: allowed("south/pool-z,west/pool-a"), want: []fwksched.Endpoint{west}},
		{name: "malformed_entry_is_ignored", request: allowed("north,,west/pool-a"), want: []fwksched.Endpoint{west}},
		{name: "empty_header_keeps_none", request: allowed("")},
		{name: "blank_header_keeps_none", request: allowed(" , ")},
		{name: "no_match_keeps_none", request: allowed("south/pool-z")},
		{name: "case_must_match", request: allowed("West/pool-a")},
		{name: "missing_namespace_keeps_none", request: allowed("pool-a")},
		{name: "empty_parts_keep_none", request: allowed("/,west/,/pool-a")},
		{name: "extra_slash_keeps_none", request: allowed("west/pool/c")},
		{name: "wrong_separator_keeps_none", request: allowed("west/pool-a;north/pool-b")},
		{name: "wildcard_keeps_none", request: allowed("*,west/*")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, newScreener(PluginType).Screen(t.Context(), tt.request, all))
		})
	}
}

func allowed(list string) *fwksched.InferenceRequest {
	return &fwksched.InferenceRequest{Headers: map[string]string{routing.AllowedEndpointsHeader: list}}
}

func TestFactory(t *testing.T) {
	t.Parallel()

	p, err := Factory("my-screener", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, PluginType, p.TypedName().Type)
	assert.Equal(t, "my-screener", p.TypedName().Name)
}
