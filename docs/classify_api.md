# Classify API

The router can answer which endpoints it would pick for a candidate inference request, without sending the request anywhere:

```text
POST /v1/classify/<inference path>
```

The endpoint is off by default. Enable it with `--enable-classify-api`. It is served on the metrics/admin server, next to [`/metrics`](../README.md) and `/v1/endpoints`.

It is meant for in-cluster clients that need the scheduling decision without the data path, for example:

- validating a router configuration change against representative traffic,
- replaying captured requests to see where they would have gone,
- testing how the router scores candidates for a prompt.

It is not for forwarding requests to a model server. Nothing is dispatched, rewritten, or reserved. A caller that forwards the request itself can [report the outcome](#reporting-an-outcome) to have it stored.

## Query-only guarantees

A classify request runs the same request-control pipeline as a real request — request-header processors, data producers, screeners, and the scheduler — then stops. Compared to the data path:

- The request is never forwarded to a model server, and no response from a model server is produced.
- Flow-control admission is skipped: no queuing, no load accounting, no saturation shedding.
- PreRequest plugins do not run, so in-flight accounting and dispatch-time plugin bookkeeping (LRU updates, dispatch reservations) never commit.
- No response headers or body are rewritten for the client.

The decision reflects the pool state at the time of the call. Because classify requests do not account as in-flight load, repeated calls return the same decision for unchanged pool state. Scheduling plugins still run and may read the endpoint datastore or observe the candidate endpoints; depending on configuration, data producers may make bounded external calls (tokenizer backends, latency-prediction sidecars) exactly as they do for real requests.

## Request format

The URL is `/v1/classify` followed by the inference path, for example:

```text
POST /v1/classify/v1/chat/completions
Content-Type: application/json

{"model": "meta-llama/Llama-3.1-8B-Instruct", "messages": [...], ...}
```

- Method: `POST` only. Other methods return `405` with an `Allow: POST` header.
- Headers: the inference request's headers, as they would be sent to the inference server. The router derives the path and method from the URL; client-supplied `:path` and `:method` are ignored. Internal routing headers and the `Authorization` header are dropped before the request enters request processing.
- Query: `track=true` tracks the request for an [outcome](#reporting-an-outcome). The rest of the query is ignored.
- Body: the inference request body, exactly as it would be sent to the inference server. It is read and parsed but not forwarded.

To restrict the decision to some endpoints, configure the [`allowed-endpoints-screener`](../pkg/epp/framework/plugins/requesthandling/screener/allowedendpoints/README.md) and list them in `x-llm-d-allowed-endpoints`.

The request is answered for the model named by `x-llm-d-model-name-rewrite`, when set, and is sanitized the same way the data path sanitizes requests before scheduling.

## Response format

`200 OK`:

```json
{
  "targetModel": "meta-llama/Llama-3.1-8B-Instruct",
  "primaryProfile": "default",
  "prefillProfile": "pd",
  "profiles": {
    "default": {
      "endpoints": [
        {
          "name": "model-server-7b79d8d4c9-abcde",
          "namespace": "default",
          "address": "10.42.0.17",
          "port": "8000",
          "rank": 0,
          "labels": {
            "app.kubernetes.io/name": "model-server",
            "pod-template-hash": "7b79d8d4c9"
          },
          "score": 0.82
        }
      ]
    }
  }
}
```

- `targetModel`: the model name the router resolved for the request, or `""` when unset.
- `primaryProfile`: the scheduling profile the router selected to run for this request.
- `prefillProfile`: the prefill scheduling profile, present only for disaggregated configurations.
- `profiles`: keyed by scheduling profile name. Each profile lists the endpoints in the order the router would try them; the first entry is where the request would go. A profile that produced no endpoints is omitted.
  - `name`, `namespace`, `address`, `port`, `rank`, `labels`: same shape as the entries of [`/v1/endpoints`](endpoints_api.md). `rank` is the port's index in the pool's target ports, or the data-parallel rank for data-parallel pods.
  - `score`: the candidate's score after the profile's scorers were applied; higher is preferred. Omitted when the profile does not score candidates.
- `outcomeId`: present only with `track=true`.

Until discovery finishes its initial sync (the InferencePool is synced in Kubernetes mode, or the discovery plugin reports ready), the endpoint returns `503` so clients do not read a not-yet-populated datastore as an empty pool; retry with backoff.

## Reporting an outcome

A classified request leaves no trace, so a repeated prompt never gains prefix affinity. A caller that sends the request itself can classify with `?track=true`, then report the endpoint it used and the status it got:

```text
POST /v1/outcomes/{outcomeId}
Content-Type: application/json

{"endpoint": {"namespace": "west", "name": "pool-a"}, "status": 200}
```

`endpoint` is named as in the classify response. `rank` is optional and defaults to 0. Any endpoint the router knows is accepted, including one the classify response did not list.

| Reported status | Effect |
| --- | --- |
| `2xx` | The request is stored against the reported endpoint: PreRequest plugins run, then the end-of-response hooks. |
| Any other | Nothing is stored. A `4xx` is a request the model server refused, so it holds no prefix for it. |

| Answer | Meaning |
| --- | --- |
| `204` | Accepted. |
| `400` | Invalid body or status, or an endpoint the router does not know. The id stays usable. |
| `404` | The id is unknown, expired, evicted, or already reported. |
| `405`, `413` | Method other than `POST`, body over 4 KiB. |
| `500` | A PreRequest plugin failed. The id is spent. |

- An id works once. It expires after 2 minutes, or after half of `--plugin-state-staleness-threshold` when that is shorter. Report when the response headers arrive rather than at the end of a long stream.
- The router keeps at most 4096 ids and 64 MiB of prompt token IDs, and drops the oldest first. The request body is not kept.
- An id is valid only on the replica that issued it, and is lost on restart.

### Plugins

PreRequest plugins and the end-of-response hooks run together when the outcome arrives. The hooks get the termination cause `not-observed`, so they take no latency or usage from it. ResponseHeader plugins do not run.

| Plugins | Effect of a `2xx` outcome |
| --- | --- |
| Approximate and precise prefix, session affinity by session ID, rendezvous, no-hit LRU | Stored as for a forwarded request, except that generated text is not indexed. |
| In-flight load, endpoint-health stall detection | Added and removed at once. The request is never visible as load. |
| Latency observer, predicted latency, latency reporter, P2P TTFT | Nothing is learned. |
| Multimodal encoder cache, LoRA residency | Nothing is learned: both need to see the response start. |
| Session state, program-aware and weighted fair share, thunder-agent | The turn is counted without usage. Flow control does not run, so wait times are missing. |
| Header, body, and token rewriting; disaggregation headers; token-based session affinity | No effect: they edit a request or response that the router does not send. |
| Disaggregated profiles | Only the primary profile is stored. The caller does not say which prefill endpoint it used. |

`endpoint-health-filter` does not learn from reported failures. It counts statuses in its ResponseHeader hook, which cannot run alone, and a `502` or `503` can come from the caller's gateway instead of the endpoint.

## Limitations

- Admission is skipped: flow control and saturation shedding do not apply to a classified request.
- Without a reported outcome, PreRequest plugins do not run, so the EPP records no in-flight load for a classified request. Repeated classifications under load can return the same endpoint.
- RequestHeader processors and data producers run, and then receive `RequestAbandoned` once the decision is made, so per-request state they hold is rolled back.
- Scheduler metrics and spans are recorded for classified requests, exactly as for real requests.

Known side effects on the query path, none of which affect routing correctness:

- The endpoint-health filter mutates per-endpoint health state when it evaluates (unhealthy transitions, ejection expiry), based on the poll status and the clock. It emits the same metrics it would for real traffic.
- The approximate-prefix producer may import peer prompt-hash sets into its local index when cross-replica synchronization is active and the syncer is not a `CrossReplicaPeerReader`. The import is idempotent and is not rolled back.
- The tokenizer producer may advance the render circuit breaker based on tokenizer backend health.
- The predicted-latency producer may call the latency predictor sidecar when `PredictInProduce` is enabled, and hangs its predictions off request-scoped state.
- Per-request plugin state keyed by request ID (latency observer, rendezvous, session affinity, no-hit LRU) is discarded on `RequestAbandoned` or reaped by the plugin-state staleness threshold (5 minutes by default).

## Errors

Error responses carry a plain-text body, not the JSON envelope used on the data path.

| Status | Meaning |
| --- | --- |
| `400` | Empty inference path, a parser could not be resolved for the path, or the body was rejected by the parser. |
| `405` | Method other than `POST`. The response carries `Allow: POST`. |
| `413` | Body larger than `--max-request-body-size` (when set). |
| `429` | The scheduler shed the request (for example a saturation filter eliminated every candidate), or no scheduling profile produced a result. The response carries `x-llm-d-request-dropped-reason` when the scheduler set one. |
| `500` | Unclassified internal error. |
| `503` | Discovery has not completed initial sync, or no endpoint can serve the request. The response carries `x-llm-d-request-dropped-reason: rejected-no-endpoints` in the latter case. |

## Access control

The endpoint shares the metrics/admin server with `/metrics`, pprof and `/v1/endpoints`, so the same exposure rules apply. When metrics endpoint authentication is enabled (`--metrics-endpoint-auth`, on by default), its authentication and authorization filters also cover this endpoint. The check is made against the request path, so a client's service account needs RBAC for `nonResourceURLs: ["/v1/classify/*"]`, and `"/v1/outcomes/*"` to report outcomes, with verb `post`, in addition to sending its token. In file-discovery mode the metrics/admin server does not apply authentication.

The body can carry prompts. The router does not send them to any model server, but keep the metrics port restricted with a NetworkPolicy, and prefer sending synthetic rather than production prompts.
