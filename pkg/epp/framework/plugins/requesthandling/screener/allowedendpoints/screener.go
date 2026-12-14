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

// Package allowedendpoints screens a request down to the endpoints listed in
// its x-llm-d-allowed-endpoints header.
package allowedendpoints

import (
	"context"
	"encoding/json"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/log"

	logutil "github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	"github.com/llm-d/llm-d-router/pkg/common/routing"
	"github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	fwkrh "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/requesthandling"
	fwksched "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/scheduling"
)

// PluginType is the type of this plugin.
const PluginType = "allowed-endpoints-screener"

const (
	entrySeparator = ","
	nameSeparator  = "/"
)

var _ fwkrh.Screener = (*screener)(nil)

type screener struct {
	typedName plugin.TypedName
}

// Factory creates the screener. It takes no parameters.
func Factory(name string, _ *json.Decoder, _ plugin.Handle) (plugin.Plugin, error) {
	return newScreener(name), nil
}

func newScreener(name string) *screener {
	return &screener{typedName: plugin.TypedName{Type: PluginType, Name: name}}
}

func (s *screener) TypedName() plugin.TypedName {
	return s.typedName
}

// Screen returns every endpoint when the header is absent. A present header,
// even an empty one, is a constraint: only listed endpoints are kept, and none
// when the list matches no candidate.
func (s *screener) Screen(ctx context.Context, request *fwksched.InferenceRequest, endpoints []fwksched.Endpoint) []fwksched.Endpoint {
	if request == nil {
		return endpoints
	}
	list, present := request.Headers[routing.AllowedEndpointsHeader]
	if !present {
		return endpoints
	}

	allowed := parseAllowed(list)
	var kept []fwksched.Endpoint
	for _, endpoint := range endpoints {
		md := endpoint.GetMetadata()
		if md == nil {
			continue
		}
		// Name rather than ID.Name, which has a rank suffix for pods: the
		// classify API reports Name.
		if allowed.Has(types.NamespacedName{Namespace: md.ID.Namespace, Name: md.Name}) {
			kept = append(kept, endpoint)
		}
	}

	if len(kept) == 0 {
		log.FromContext(ctx).V(logutil.DEBUG).Info("no allowed endpoint is a candidate", "allowed", list)
	}
	return kept
}

// parseAllowed parses "west/pool-a, north/pool-b". It skips malformed entries,
// which can only narrow the result.
func parseAllowed(list string) sets.Set[types.NamespacedName] {
	allowed := sets.New[types.NamespacedName]()
	for entry := range strings.SplitSeq(list, entrySeparator) {
		namespace, name, _ := strings.Cut(strings.TrimSpace(entry), nameSeparator)
		if namespace == "" || name == "" || strings.Contains(name, nameSeparator) {
			continue
		}
		allowed.Insert(types.NamespacedName{Namespace: namespace, Name: name})
	}
	return allowed
}
