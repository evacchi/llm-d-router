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

// Package snapshot implements a datalayer source that learns endpoints and
// their metrics from HTTP snapshots pushed by an external agent, rather than
// from watching Kubernetes or polling the endpoints.
//
// The plugin plays the EndpointDiscovery role file-discovery has: each
// accepted snapshot is the full endpoint set, applied through Upsert and
// Delete before its metrics are buffered for the collector tick.
package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	logutil "github.com/llm-d/llm-d-router/pkg/common/observability/logging"
	fwkdl "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/datalayer"
	fwkplugin "github.com/llm-d/llm-d-router/pkg/epp/framework/interface/plugin"
	"github.com/llm-d/llm-d-router/pkg/epp/metrics"
)

const PluginType = "snapshot-source"

// SnapshotVersion is the only payload version this plugin accepts.
const SnapshotVersion = 1

const (
	phaseAvailable   = "Available"
	phasePending     = "Pending"
	phaseDegraded    = "Degraded"
	phaseUnavailable = "Unavailable"
)

const defaultMaxAge = 30 * time.Second

// Rejection is a snapshot refused before anything is applied. Reason is a
// metrics.SnapshotRejection* value and becomes the reason label of the
// rejected metric; the HTTP handler maps it to a 400 response.
type Rejection struct {
	Reason string
	Err    error
}

func (e *Rejection) Error() string { return e.Err.Error() }
func (e *Rejection) Unwrap() error { return e.Err }

func rejectf(reason, format string, args ...any) *Rejection {
	return &Rejection{Reason: reason, Err: fmt.Errorf(format, args...)}
}

// ErrNotStarted reports that no discovery notifier has been bound yet, so
// there is nowhere to apply a snapshot. The HTTP handler maps it to 503.
var ErrNotStarted = errors.New("snapshot source has not started")

// Snapshot is the top-level payload pushed to the snapshot endpoint.
type Snapshot struct {
	Version   int             `json:"version"`
	Endpoints []SnapshotEntry `json:"endpoints"`
}

// SnapshotEntry is one endpoint in a snapshot. Metrics are optional; a metric
// absent from an entry is cleared on the endpoint. Address and Port are needed
// only when something in the EPP or a proxy behind it connects to the endpoint.
type SnapshotEntry struct {
	Namespace  string            `json:"namespace"`
	Name       string            `json:"name"`
	Address    string            `json:"address,omitempty"`
	Port       string            `json:"port,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
	Phase      string            `json:"phase,omitempty"`
	Metrics    *MetricValues     `json:"metrics,omitempty"`
}

// MetricValues carries the raw, unnormalized values for one entry.
// kvCacheUsage is a 0..1 ratio; the counts may be fractional averages.
type MetricValues struct {
	KVCacheUsage     *float64 `json:"kvCacheUsage,omitempty"`
	WaitingQueueSize *float64 `json:"waitingQueueSize,omitempty"`
	RunningRequests  *float64 `json:"runningRequests,omitempty"`
}

// ApplyResult reports what a snapshot did to the endpoint set.
type ApplyResult struct {
	// Endpoints is the number of entries in the snapshot.
	Endpoints int `json:"endpoints"`
	// Added is the number of endpoints the snapshot created.
	Added int `json:"added"`
	// Removed is the number of previously known endpoints the snapshot dropped.
	Removed int `json:"removed"`
}

// DecodeSnapshot parses and validates a snapshot body. The whole snapshot is
// rejected on any invalid entry; nothing is applied. Unknown JSON fields are
// ignored so callers can add fields ahead of the EPP.
func DecodeSnapshot(body []byte) (*Snapshot, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, rejectf(metrics.SnapshotRejectionMalformed, "empty body")
	}
	var snap Snapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		return nil, rejectf(metrics.SnapshotRejectionMalformed, "invalid snapshot: %v", err)
	}
	if snap.Version != SnapshotVersion {
		return nil, rejectf(metrics.SnapshotRejectionVersion, "unsupported snapshot version %d, want %d", snap.Version, SnapshotVersion)
	}
	incoming := make(map[types.NamespacedName]struct{}, len(snap.Endpoints))
	for i := range snap.Endpoints {
		entry := &snap.Endpoints[i]
		if err := entry.validate(); err != nil {
			return nil, err
		}
		id := entry.id()
		if _, exists := incoming[id]; exists {
			return nil, rejectf(metrics.SnapshotRejectionMalformed, "endpoints[%d]: duplicate endpoint %s", i, id)
		}
		incoming[id] = struct{}{}
		if entry.Phase == "" {
			entry.Phase = phaseAvailable
		}
	}
	return &snap, nil
}

func (e *SnapshotEntry) id() types.NamespacedName {
	return types.NamespacedName{Namespace: e.Namespace, Name: e.Name}
}

func (e *SnapshotEntry) validate() error {
	if e.Namespace == "" {
		return rejectf(metrics.SnapshotRejectionMalformed, "endpoint %q: namespace is required", e.Name)
	}
	if e.Name == "" {
		return rejectf(metrics.SnapshotRejectionMalformed, "endpoint in namespace %q: name is required", e.Namespace)
	}
	if (e.Address == "") != (e.Port == "") {
		return rejectf(metrics.SnapshotRejectionMalformed, "endpoint %s: address and port go together", e.id())
	}
	if e.Port != "" {
		port, err := strconv.Atoi(e.Port)
		if err != nil || port < 1 || port > 65535 {
			return rejectf(metrics.SnapshotRejectionMalformed, "endpoint %s: invalid port %q", e.id(), e.Port)
		}
	}
	switch e.Phase {
	case "", phaseAvailable, phasePending, phaseDegraded, phaseUnavailable:
	default:
		return rejectf(metrics.SnapshotRejectionMalformed, "endpoint %s: unknown phase %q", e.id(), e.Phase)
	}
	return nil
}

// mailboxEntry is one pending metrics payload for an endpoint. dispatched
// flips once the collector tick has handed the entry to the extractors; a new
// snapshot overwrites the entry and clears dispatched.
type mailboxEntry struct {
	entry      SnapshotEntry
	receivedAt time.Time
	dispatched bool
}

// params is the user-facing configuration of the plugin.
type params struct {
	// MaxAge is how long a pushed entry stays fresh for dispatch, as a
	// duration string (e.g. "30s"). Staleness past maxAge is a failed poll.
	// Empty means the default of 30s.
	MaxAge string `json:"maxAge"`
}

// SnapshotSource is an EndpointDiscovery and a PollingDispatcher fed by
// pushed snapshots. The discovery notifier and the mailbox are bound by the
// same instance in both roles.
type SnapshotSource struct {
	typedName fwkplugin.TypedName
	maxAge    time.Duration

	mu         sync.Mutex
	notifier   fwkdl.DiscoveryNotifier
	endpoints  map[types.NamespacedName]struct{}
	mailbox    map[types.NamespacedName]*mailboxEntry
	extractors []fwkdl.PollingExtractor[SnapshotEntry]

	ready     chan struct{}
	readyOnce sync.Once
}

var (
	_ fwkdl.EndpointDiscovery = (*SnapshotSource)(nil)
	_ fwkdl.PollingDispatcher = (*SnapshotSource)(nil)
	_ fwkplugin.StateDumper   = (*SnapshotSource)(nil)
	_ Applier                 = (*SnapshotSource)(nil)
)

// Applier is the one-method interface the HTTP snapshot handler reaches this
// plugin with. Body is the raw request body; a *Rejection error means the
// snapshot was refused and nothing was applied.
type Applier interface {
	ApplySnapshot(ctx context.Context, body []byte) (ApplyResult, error)
}

// Factory is the plugin factory for snapshot-source.
func Factory(name string, parameters *json.Decoder, _ fwkplugin.Handle) (fwkplugin.Plugin, error) {
	p := &params{}
	if parameters != nil {
		if err := parameters.Decode(p); err != nil {
			return nil, fmt.Errorf("snapshot-source: failed to parse parameters: %w", err)
		}
	}
	maxAge := defaultMaxAge
	if p.MaxAge != "" {
		parsed, err := time.ParseDuration(p.MaxAge)
		if err != nil {
			return nil, fmt.Errorf("snapshot-source: invalid maxAge %q: %w", p.MaxAge, err)
		}
		if parsed <= 0 {
			return nil, fmt.Errorf("snapshot-source: maxAge must be positive, got %s", parsed)
		}
		maxAge = parsed
	}
	if name == "" {
		name = PluginType
	}
	return &SnapshotSource{
		typedName: fwkplugin.TypedName{Type: PluginType, Name: name},
		maxAge:    maxAge,
		endpoints: make(map[types.NamespacedName]struct{}),
		mailbox:   make(map[types.NamespacedName]*mailboxEntry),
		ready:     make(chan struct{}),
	}, nil
}

// TypedName returns the type and name of the plugin.
func (s *SnapshotSource) TypedName() fwkplugin.TypedName { return s.typedName }

// Interval returns zero: the source runs on every base collector tick.
func (s *SnapshotSource) Interval() time.Duration { return 0 }

// Ready returns a channel closed after the first accepted snapshot.
func (s *SnapshotSource) Ready() <-chan struct{} { return s.ready }

// Start binds the discovery notifier and blocks until ctx is cancelled.
// Endpoints are applied by ApplySnapshot, not here, so Start has nothing to
// load; the first snapshot closes Ready.
func (s *SnapshotSource) Start(ctx context.Context, notifier fwkdl.DiscoveryNotifier) error {
	if notifier == nil {
		return errors.New("snapshot-source: notifier is required")
	}
	s.mu.Lock()
	s.notifier = notifier
	s.mu.Unlock()
	<-ctx.Done()
	return nil
}

// ApplySnapshot decodes body and, if it is a valid snapshot, applies it:
// Upsert for every entry, then Delete for every previously known endpoint the
// snapshot no longer lists, then the mailbox is filled. Nothing is applied
// when the snapshot is refused.
func (s *SnapshotSource) ApplySnapshot(ctx context.Context, body []byte) (ApplyResult, error) {
	snap, err := DecodeSnapshot(body)
	if err != nil {
		return ApplyResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.notifier == nil {
		return ApplyResult{}, ErrNotStarted
	}

	now := time.Now()
	incoming := make(map[types.NamespacedName]struct{}, len(snap.Endpoints))
	result := ApplyResult{Endpoints: len(snap.Endpoints)}
	for i := range snap.Endpoints {
		entry := &snap.Endpoints[i]
		id := entry.id()
		incoming[id] = struct{}{}
		if _, known := s.endpoints[id]; !known {
			result.Added++
		}
		s.notifier.Upsert(endpointMetadata(entry))
	}
	for id := range s.endpoints {
		if _, ok := incoming[id]; !ok {
			s.notifier.Delete(id)
			result.Removed++
		}
	}
	s.endpoints = incoming

	for id := range s.mailbox {
		if _, ok := incoming[id]; !ok {
			delete(s.mailbox, id)
		}
	}
	for i := range snap.Endpoints {
		entry := snap.Endpoints[i]
		s.mailbox[entry.id()] = &mailboxEntry{entry: entry, receivedAt: now}
	}

	s.readyOnce.Do(func() { close(s.ready) })
	logger := log.FromContext(ctx)
	logger.V(logutil.DEFAULT).Info("applied snapshot", "endpoints", result.Endpoints, "added", result.Added, "removed", result.Removed)
	return result, nil
}

func endpointMetadata(entry *SnapshotEntry) *fwkdl.EndpointMetadata {
	metricsHost := ""
	if entry.Address != "" {
		metricsHost = net.JoinHostPort(entry.Address, entry.Port)
	}
	return &fwkdl.EndpointMetadata{
		ID:          entry.id(),
		Name:        entry.Name,
		Address:     entry.Address,
		Port:        entry.Port,
		MetricsHost: metricsHost,
		Labels:      entry.Labels,
		Attributes:  entry.Attributes,
	}
}

const maxDebugDumpEndpoints = 100

// endpointState is the sanitized per-endpoint state returned by DumpState.
type endpointState struct {
	Endpoint   string  `json:"endpoint"`
	Phase      string  `json:"phase"`
	AgeSeconds float64 `json:"ageSeconds"`
}

// snapshotState is the sanitized snapshot returned by DumpState. Endpoint
// names are included for debugging, never as metric labels.
type snapshotState struct {
	Endpoints      []endpointState `json:"endpoints"`
	TotalEndpoints int             `json:"totalEndpoints"`
	MaxEndpoints   int             `json:"maxEndpoints"`
}

// DumpState reports the phase and age of each entry in the mailbox, sorted
// and capped to maxDebugDumpEndpoints.
func (s *SnapshotSource) DumpState() (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	states := make([]endpointState, 0, len(s.mailbox))
	for id, entry := range s.mailbox {
		states = append(states, endpointState{
			Endpoint:   id.String(),
			Phase:      entry.entry.Phase,
			AgeSeconds: now.Sub(entry.receivedAt).Seconds(),
		})
	}
	sort.Slice(states, func(i, j int) bool { return states[i].Endpoint < states[j].Endpoint })
	total := len(states)
	if len(states) > maxDebugDumpEndpoints {
		states = states[:maxDebugDumpEndpoints]
	}
	return json.Marshal(snapshotState{Endpoints: states, TotalEndpoints: total, MaxEndpoints: maxDebugDumpEndpoints})
}

// Dispatch hands the endpoint's pending entry to the bound extractors. A
// returned error is a failed poll, with the same consequences as a failed
// scrape.
func (s *SnapshotSource) Dispatch(ctx context.Context, ep fwkdl.Endpoint) error {
	id := ep.GetMetadata().ID
	now := time.Now()

	s.mu.Lock()
	pending, ok := s.mailbox[id]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("no snapshot entry for endpoint %s", id)
	}
	if pending.entry.Phase == phaseUnavailable {
		s.mu.Unlock()
		return fmt.Errorf("endpoint %s is unavailable", id)
	}
	if age := now.Sub(pending.receivedAt); age > s.maxAge {
		s.mu.Unlock()
		return fmt.Errorf("snapshot entry for endpoint %s is stale (age %s, maxAge %s)", id, age, s.maxAge)
	}
	if pending.dispatched {
		s.mu.Unlock()
		return nil
	}
	pending.dispatched = true
	entry := pending.entry
	s.mu.Unlock()

	in := fwkdl.PollInput[SnapshotEntry]{Payload: entry, Endpoint: ep}
	s.mu.Lock()
	exts := slices.Clone(s.extractors)
	s.mu.Unlock()
	for _, ext := range exts {
		if ctx.Err() != nil {
			return nil
		}
		extCtx, cancel := context.WithTimeout(ctx, defaultExtractorTimeout)
		s.runExtractor(extCtx, ext, in)
		cancel()
	}
	return nil
}

const defaultExtractorTimeout = time.Second

// AppendExtractor binds ext as a typed PollingExtractor[SnapshotEntry].
func (s *SnapshotSource) AppendExtractor(ext fwkplugin.Plugin) error {
	typed, ok := ext.(fwkdl.PollingExtractor[SnapshotEntry])
	if !ok {
		return fmt.Errorf("snapshot-source: extractor %s: expected %s, got %T",
			ext.TypedName(), "PollingExtractor[SnapshotEntry]", ext)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.extractors = append(s.extractors, typed)
	return nil
}

// runExtractor invokes ext under panic recovery; both failures and panics
// increment LlmdDataLayerExtractErrorsTotal and do not surface as poll errors.
func (s *SnapshotSource) runExtractor(ctx context.Context, ext fwkdl.PollingExtractor[SnapshotEntry], in fwkdl.PollInput[SnapshotEntry]) {
	logger := log.FromContext(ctx)
	srcType := s.typedName.Type
	extType := ext.TypedName().Type
	defer func() {
		if r := recover(); r != nil {
			metrics.RecordDataLayerExtractError(srcType, extType)
			logger.Error(fmt.Errorf("%v", r), "extractor panicked",
				"source", s.typedName, "extractor", ext.TypedName())
		}
	}()
	if err := ext.Extract(ctx, in); err != nil {
		metrics.RecordDataLayerExtractError(srcType, extType)
		logger.V(logutil.DEBUG).Info("extract failed", "source", s.typedName, "extractor", ext.TypedName(), "err", err)
	}
}
