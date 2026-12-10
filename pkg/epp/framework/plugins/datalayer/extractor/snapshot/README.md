# Snapshot Extractor

**Type:** `snapshot-extractor`

> [!NOTE]
> This plugin is registered as Alpha. It requires `--allow-experimental-plugins`.

The Snapshot Extractor is a `PollingExtractor` over a snapshot entry, the
counterpart of `core-metrics-extractor` for the
[snapshot source](../../../source/snapshot/README.md). It writes the
endpoint's core `Metrics` and sets `UpdateTime` to the extraction time.

## Attributes produced

| `Metrics` field | Entry field |
|---|---|
| `WaitingQueueSize` | `waitingQueueSize` |
| `RunningRequestsSize` | `runningRequests` |
| `KVCacheUsagePercent` | `kvCacheUsage` |

Metrics absent from the entry keep their previous value and their sample
time does not advance. The plugin invents no neutral default.

A non-finite or negative value is dropped; `kvCacheUsage` is clamped to
0..1. Count values are truncated to an integer. Each observed value is also
published as a `ScalarMetricValue` under `ScalarMetricDataKey` with a scalar
sample under `ScalarSampleDataKey`, origin `snapshot-extractor`, so
consumers of either form see no difference from a `core-metrics-extractor`
scrape.

`ActiveModels`, `MaxActiveModels` and the cache block fields are not fed.

## Configuration

The plugin takes no parameters.

```yaml
plugins:
  - type: snapshot-extractor
```
