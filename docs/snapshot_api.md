# Snapshot ingest API

The router can accept a snapshot of the endpoint set and each endpoint's
metrics over HTTP:

```text
POST /v1/snapshots
Content-Type: application/json
```

A snapshot is the full endpoint set. The router creates and removes endpoints
to match it and writes each entry's values into the same `Metrics` fields a
scrape writes, so scorers, detectors and the pool aggregate gauges run
unchanged. Endpoints fed this way are not scraped.

This is a proof of concept. Both plugins involved are registered as Alpha and
require `--allow-experimental-plugins`. In Kubernetes mode the endpoint is not
served. Access control mirrors
[`/v1/endpoints`](endpoints_api.md): in file-discovery mode the
metrics/admin server applies no authentication, so restrict the metrics port
with a NetworkPolicy to the callers that need it.

The EPP is a collector, not a decider. Authentication and coordination stay
with the caller: who pushes, how often, and from which sites.

## Payload

```json
{
  "version": 1,
  "endpoints": [
    {
      "namespace": "east",
      "name": "pool-a",
      "address": "10.0.0.12",
      "port": "8000",
      "labels": {"site": "east"},
      "phase": "Available",
      "metrics": {
        "kvCacheUsage": 0.4,
        "waitingQueueSize": 3,
        "runningRequests": 5
      }
    }
  ]
}
```

| Field | Required | Meaning |
|---|---|---|
| `version` | yes | `1`. Any other value is refused. |
| `endpoints[].namespace`, `name` | yes | The endpoint's ID. |
| `address`, `port` | no | Where the endpoint serves. Give both or neither. `port` is 1-65535. Required when a proxy routes through this EPP, or a plugin connects to the endpoint. A caller that only uses the [classify API](classify_api.md) can omit them. |
| `labels`, `attributes` | no | As in a file-discovery entry. |
| `phase` | no | `Available`, `Pending`, `Degraded` or `Unavailable`. Default `Available`. |
| `metrics.kvCacheUsage` | no | KV-cache utilization, a 0..1 ratio. Clamped to 0..1. |
| `metrics.waitingQueueSize` | no | Queued requests. May be fractional, for example an average per pod. |
| `metrics.runningRequests` | no | Running requests. May be fractional. |

Unknown JSON fields are ignored, so a caller can add fields ahead of the EPP.
Every metric is optional. Duplicate endpoints within one snapshot are
refused.

## Metrics and scorers

`endpoint-attribute-scorer` ranks fractional counts. `queue-scorer`,
`running-requests-size-scorer` and the other consumers of the core `Metrics`
read counts truncated to an integer, so 0.9 and 0.1 tie.

```yaml
plugins:
  - type: endpoint-attribute-scorer
    name: site-queue
    parameters:
      attributeKey: WaitingQueueSize # or RunningRequestsSize
      algorithm:
        type: linear_lower_is_better
```

One push without a metric, or with a negative value for it, clears the metric:

| Consumer | Effect on the endpoint |
|---|---|
| `endpoint-attribute-scorer` | Scores 0 for the cleared metric. Other metrics keep their score. |
| Scorers on the core `Metrics` | Unscored for every metric, as if never measured, until a push carries all metrics sent earlier. |
| Pool average gauges | Left out, like an endpoint with stale metrics. |
| `utilization-filter`, per-endpoint queue gauge | Read 0: they do not check whether the endpoint was measured. |

A metric never sent for an endpoint does not affect its other metrics, but
consumers of the core `Metrics` read it as 0. Do not configure a core scorer
for a metric that some endpoints never send.

A snapshot replaces the full endpoint set. Endpoints the snapshot lists are
upserted; endpoints the EPP tracks but the snapshot omits are deleted; then
the payload fans out to the data-layer sources. Endpoints leave only when a
snapshot omits them. Missing pushes make endpoints stale; they do not remove
them.

## Response

| Code | Case |
|---|---|
| 200 | Applied. The body reports counts, for example `{"endpoints": 3, "added": 1, "removed": 0}`. |
| 400 | Body is not a snapshot, the version is not `1`, or an entry is invalid. Nothing is applied. |
| 405 | Method other than `POST`. |
| 413 | Body over 8 MiB. |
| 503 | The snapshot source has not started. Retry with backoff. |

## Lifecycle

`snapshot-source` is both the discovery plugin (the role `file-discovery`
has) and a data-layer source whose `Dispatch` reads a mailbox holding the
last entry per endpoint. `Ready` closes after the first snapshot. An entry
not dispatched within `maxAge` (default `30s`, configured with `maxAge` on
the plugin) stops being served and polls for that endpoint fail until the
next push. An entry whose phase is `Unavailable` fails its polls.

Endpoints fed this way are not scraped. `UpdateTime` advances once per
extracted push that carries metrics, so push more often than the staleness thresholds of the
configured consumers.

Extraction lags a push by at most one tick (`--refresh-metrics-interval`).

## Constraints on the caller

- Push each endpoint more often than `maxAge`.
- One writer. A snapshot replaces the whole endpoint set, so two callers
  pushing different sets remove each other's endpoints.
- Serialize pushes. The EPP keeps the last one it receives.
- The EPP trusts the body. Any caller that reaches the port can write any
  endpoint.

## Configuration

```yaml
plugins:
  - type: snapshot-source
    name: snapshot-source
    parameters:
      maxAge: 30s
  - type: snapshot-extractor
dataLayer:
  injectDefaults: false
  discovery:
    endpoints:
      pluginRef: snapshot-source
  sources:
    - pluginRef: snapshot-source
      extractors:
        - pluginRef: snapshot-extractor
```

`injectDefaults: false` keeps the config from adding the scraping
`metrics-data-source`, which would poll the same endpoints for model-server
metrics.

`endpoint-health-filter` reads poll outcomes of `metrics-data-source` by
default. Its `pollSource` must name the snapshot source.

Both plugins are registered as Alpha.

## Observability

- `llm_d_epp_datalayer_snapshot_applied_total{source}` counts applied
  snapshots.
- `llm_d_epp_datalayer_snapshot_rejected_total{source,reason}` counts
  rejected snapshots. `reason` is `malformed`, `version` or `too_large`.
- `/debug/plugins/state` reports, per endpoint, the entry's phase and age,
  capped at 100 entries.

Endpoint names never become labels.
