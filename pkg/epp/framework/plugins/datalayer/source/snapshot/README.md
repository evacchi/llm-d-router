# Snapshot Source

**Type:** `snapshot-source`

> [!NOTE]
> This plugin is registered as Alpha. It requires `--allow-experimental-plugins`.

The Snapshot Source is an `EndpointDiscovery` plugin, in the role
`file-discovery` has, that receives the endpoint set and each endpoint's
metrics over HTTP POST instead of reading it from disk or the Kubernetes API.
The endpoints and metrics arrive through `POST /v1/snapshots` on the
metrics/admin server; see [snapshot_api.md](../../../../../../../docs/snapshot_api.md).

## What it does

1.  Receives a snapshot payload: the full endpoint set with per-endpoint
    metrics.
2.  Calls `Upsert` for every entry in the payload, then `Delete` for every
    endpoint it created that the payload no longer lists, in that order.
3.  Holds the last entry per endpoint in a mailbox and serves it to the
    collector tick through `Dispatch`, the role `HTTPDataSource.Dispatch`
    has for a scrape source. Extractors paired with the source read the
    entry instead of a scraped response.

A metric missing from an entry is cleared on the endpoint; see
[Metrics and scorers](../../../../../../../docs/snapshot_api.md#metrics-and-scorers).

A snapshot is the full endpoint set. Endpoints leave only when a snapshot
omits them. Endpoints fed this way are not scraped.

`Ready` closes after the first snapshot. Until then, consumers that gate on
`Ready` (such as the classify API) answer `503`.

## Dispatch

Per endpoint, per collector tick:

| Mailbox state | Result |
|---|---|
| Entry not yet dispatched, within `maxAge` | Run extractors, return nil. |
| Entry already dispatched, within `maxAge` | Return nil, run nothing. |
| No entry, or receive time older than `maxAge` | Return an error. |
| Entry with phase `Unavailable` | Return an error. |

An error is a failed poll, with the same consequences as a failed scrape.
The mailbox keeps the last entry per endpoint, with its receive time; a newer
entry overwrites an undrained one, so no backlog forms.

## Configuration

-   `maxAge` (string, optional): the age after which an undrained entry
    stops being served, for example `"30s"`. Default `30s`.

```yaml
plugins:
  - type: snapshot-source
    name: snapshot-source
    parameters:
      maxAge: 30s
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
`metrics-data-source`, which would poll the same endpoints.
