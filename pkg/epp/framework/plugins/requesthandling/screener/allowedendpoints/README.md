# Allowed Endpoints Screener

**Type:** `allowed-endpoints-screener`
**Interfaces:** `requesthandling.Screener`

Keeps only the endpoints listed in the request's `x-llm-d-allowed-endpoints` header.

## What It Does

The caller decides which endpoints a request may use, for example the sites a
policy allows. The EPP schedules among them.

```text
x-llm-d-allowed-endpoints: west/pool-a, north/pool-b
```

## How It Works

An entry is the `namespace/name` of an endpoint, as the
[classify API](../../../../../../../docs/classify_api.md#response-format)
reports them. Matching is exact. A pod name keeps every rank of the pod.

| Header | Endpoints kept |
| --- | --- |
| Absent | All |
| Lists candidates | Those listed |
| Empty, malformed, or matches no candidate | None: the request fails with `503` |
| Some entries malformed or unknown | Those matched by the other entries |

EPP removes the header from the request it forwards to the model server.

## Inputs Consumed

- The `x-llm-d-allowed-endpoints` request header.

## Configuration

The screener takes no parameters. It is an Alpha plugin and requires
`--allow-experimental-plugins`.

```yaml
plugins:
- type: allowed-endpoints-screener
```

The screener is discovered from the top-level `plugins` list. Do not add it to a
scheduling profile.

## Limitations

- EPP cannot tell the caller's list from a client's. The caller must overwrite
  any client-supplied value, and send the header on every request it restricts.
- Without this plugin in the configuration, the header has no effect.
- Screeners do not run on the ext_proc path for bodyless requests and WebSocket
  upgrades: EPP routes those to a random endpoint.
- A fail-open proxy routes without EPP when EPP is down, so the list is not
  applied.
- The classify API joins repeated header lines. On the ext_proc path, the last
  line replaces the others.
- The coordinator drops the header from client requests.

## Related Documentation

- [Request control](../../../../../../../docs/architecture.md#request-control):
  where screeners run.
