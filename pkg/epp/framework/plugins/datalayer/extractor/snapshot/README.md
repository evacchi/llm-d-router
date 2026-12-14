# Snapshot Extractor

**Type:** `snapshot-extractor`

> [!NOTE]
> This plugin is registered as Alpha. It requires `--allow-experimental-plugins`.

The Snapshot Extractor is a `PollingExtractor` over a snapshot entry, the
counterpart of `core-metrics-extractor` for the
[snapshot source](../../../source/snapshot/README.md). It writes the
endpoint's core `Metrics` and sets `UpdateTime` to the extraction time, or to
zero when a metric is cleared.

## Attributes produced

| `Metrics` field | Entry field |
|---|---|
| `WaitingQueueSize` | `waitingQueueSize` |
| `RunningRequestsSize` | `runningRequests` |
| `KVCacheUsagePercent` | `kvCacheUsage` |

`kvCacheUsage` is clamped to 0..1. Each observed value is also published as a
`ScalarMetricValue` under `ScalarMetricDataKey` with a scalar sample under
`ScalarSampleDataKey`, origin `snapshot-extractor`. Counts are truncated to an
integer in `Metrics` and keep their fraction in the attribute and the sample,
as in a `core-metrics-extractor` scrape.

A non-finite or negative value counts as absent. A metric absent from the entry
loses its attribute and sample. If an earlier entry carried it, its `Metrics`
field becomes 0 and `UpdateTime` becomes zero, so scorers on `Metrics` treat
the endpoint as never measured instead of reading an empty queue or cache. See
[Metrics and scorers](../../../../../../../docs/snapshot_api.md#metrics-and-scorers).

`ActiveModels`, `MaxActiveModels` and the cache block fields are not fed.

## Configuration

The plugin takes no parameters.

```yaml
plugins:
  - type: snapshot-extractor
```
