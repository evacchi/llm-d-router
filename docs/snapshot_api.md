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
| `address`, `port` | yes | Where requests for the endpoint go. `port` is 1-65535. |
| `labels`, `attributes` | no | As in a file-discovery entry. |
| `phase` | no | `Available`, `Pending`, `Degraded` or `Unavailable`. Default `Available`. |
| `metrics.kvCacheUsage` | no | KV-cache utilization, a 0..1 ratio. Clamped to 0..1. |
| `metrics.waitingQueueSize` | no | Raw count of queued requests. Truncated to an integer. |
| `metrics.runningRequests` | no | Raw count of running requests. Truncated to an integer. |

Unknown JSON fields are ignored, so a caller can add fields ahead of the EPP.
Every metric is optional. Duplicate endpoints within one snapshot are
refused.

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
extracted push, so push more often than the staleness thresholds of the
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
