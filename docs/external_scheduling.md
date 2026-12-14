# Scheduling for a caller that forwards requests itself

A gateway that picks between sites, clusters or pools can use the EPP for the
decision and keep the data path. The EPP sees neither the requests nor the
endpoints' metrics: the caller supplies both.

```text
caller                                          EPP
  |  POST /v1/snapshots      sites and load      |  on an interval
  |--------------------------------------------->|
  |  POST /v1/classify/<path>?track=true         |  per request
  |  x-llm-d-allowed-endpoints: west/pool-a, ... |
  |--------------------------------------------->|
  |<---------------- ranked sites, outcomeId ----|
  |  forwards the request to a site              |
  |  POST /v1/outcomes/{outcomeId}               |  on response headers
  |--------------------------------------------->|  stores the prefix
```

See [Snapshot API](snapshot_api.md) and [Classify API](classify_api.md).

Run one EPP per caller. A snapshot replaces the whole endpoint set, and an
outcome id is valid only on the replica that issued it.

The three APIs are served unauthenticated on the metrics port, on all
interfaces. Restrict access to it, for example with a NetworkPolicy.

## Configuration

Start the EPP with `--enable-classify-api` and `--allow-experimental-plugins`.

```yaml
apiVersion: llm-d.ai/v1
kind: EndpointPickerConfig
plugins:
  - type: snapshot-source
    parameters:
      maxAge: 10s
  - type: snapshot-extractor
  - type: single-profile-handler
  - type: allowed-endpoints-screener
  - type: endpoint-health-filter
    parameters:
      pollSource: snapshot-source
      pollFailureThreshold: 2
      pollFailureDuration: 1s
  # Drops sites with stale metrics. Keep the threshold above the push interval.
  - type: utilization-detector
    parameters:
      queueDepthThreshold: 1000000
      kvCacheUtilThreshold: 1
      metricsStalenessThreshold: 2s
  - type: inflight-load-producer
  - type: approx-prefix-cache-producer
  - type: prefix-cache-affinity-filter
    parameters:
      affinityThreshold: 0.6
      deepestOnly: true
      maxTTFTPenaltyMs: 60000
      queueWaitKVCacheThreshold: 0.000001
      peakPrefillThroughput: 667
  - type: endpoint-attribute-scorer
    name: site-queue
    parameters:
      attributeKey: WaitingQueueSize
      algorithm:
        type: linear_lower_is_better
        normalization:
          fixedRange:
            min: 0
            max: 10
  - type: endpoint-attribute-scorer
    name: site-kv-cache
    parameters:
      attributeKey: KVCacheUsagePercent
      algorithm:
        type: linear_lower_is_better
        normalization:
          fixedRange:
            min: 0
            max: 1
  - type: weighted-random-picker
schedulingProfiles:
  - name: default
    plugins:
      - pluginRef: endpoint-health-filter
      - pluginRef: utilization-detector
      - pluginRef: prefix-cache-affinity-filter
      - pluginRef: site-queue
      - pluginRef: site-kv-cache
      - pluginRef: weighted-random-picker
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

## When a conversation moves

The affinity filter keeps a conversation on its site until the site's estimated
wait exceeds the best other site's by more than `maxTTFTPenaltyMs`. Outcomes do
not count as completions, so the filter assumes its slowest rate, one queued
request per 30 s. The wait is then `queue * 30 s`, and 60000 ms allows a lead of
about two queued requests. Traffic forwarded through the same EPP changes the
rate and breaks this calibration.

The filter reads the queue as an integer and ignores it at 0 KV-cache usage.
