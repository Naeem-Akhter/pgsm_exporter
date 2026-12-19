# Stability policy

Dashboards, alerts and recording rules break when a metric is renamed,
so every metric pgsm_exporter exposes has a stability level that says how
much it can change. The levels are listed in
[`metrics.lock`](https://github.com/Naeem-Akhter/pgsm_exporter/blob/main/metrics.lock)
and in the [metrics table](metrics.md), and CI enforces them.

## Levels

| Level | What may change | Before removal |
|---|---|---|
| **stable** | Nothing before 2.0. A new label may be added only if it does not split existing series. | Not removed before 2.0; deprecated for at least one minor release first |
| **beta** | Name, labels or meaning, but only through deprecation | Deprecated for at least one minor release |
| **alpha** | Anything, in any release; the CHANGELOG says what changed | No notice |
| **deprecated** | Nothing; it is still exported next to its replacement | Removed in a later minor release (stable: in 2.0) |

A beta metric may be promoted to stable. Any other change of level is a
deprecation.

With `--config.targets`, every metric of a target also carries a
`target` label. It is not in `metrics.lock`: it is added only in that
mode, which did not exist before, so it splits no existing series. Its
name is stable.

### What is at which level

- **Stable:** the per-query counters (`pg_stat_monitor_query_{calls,exec_time_seconds,rows,shared_blks_hit,shared_blks_read}_total`),
  the latency histogram, errors by SQLSTATE, `pg_up`, the extension and
  bucket settings gauges, and the exporter's own scrape metrics.
- **Beta:** plan changes, workload attribution, the `pg_stat_statements`
  and `health` modules, and the module framework metrics.
- **Alpha:** the `activity`, `wait_sampling` and `custom` modules'
  metrics, and the history store's. The user's own custom metrics are theirs and are not covered.

## Other interfaces

The same levels apply to the exporter's other public interfaces:

| Interface | Level |
|---|---|
| Command-line flags and their environment variables | stable for flags that exist in v0.6.0; new flags start beta |
| `/api/v1/queries`, `/api/v1/report` JSON fields | beta |
| `/api/v1/compare`, `/api/v1/queries/{queryid}/index` | alpha |
| History store tables (`pgsm.*`) | alpha |
| MCP tool names and input/output schemas | alpha |
| OpenTelemetry receiver `postgresql.query.*` metrics | alpha, until they follow the OpenTelemetry database semantic conventions |
| Mixin recording rule names (`pgsm:*`) | beta |
| Alert names | beta |

A field may be added to a JSON response at any level; clients must ignore
fields they do not know.

## Deprecating a metric

1. Add the replacement, if any, at alpha or beta.
2. Change the old metric's level in `metrics.lock` to `deprecated` and say
   in its HELP text what replaces it.
3. Note it under "Deprecated" in the CHANGELOG, with the replacement and
   the release that removes it.
4. Keep exporting both for at least one minor release.
5. Remove the old metric and its `metrics.lock` line.

## How CI enforces it

- A unit test (`internal/stability`) builds every collector with every
  module on and compares each metric's name and labels with
  `metrics.lock`. A new, renamed or relabelled metric fails the test until
  `metrics.lock` is updated, so the change shows in the pull request diff:

    ```bash
    go test ./internal/stability -update   # new metrics get alpha
    ```

- On pull requests, `hack/check-metrics-lock.sh` compares `metrics.lock`
  with the base branch's copy and fails if a stable or beta metric was
  removed, relabelled or demoted without being marked `deprecated` first.
