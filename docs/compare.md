# What got slower, and why

The exporter compares every tracked query between two windows and
explains what changed. It ranks the queries that got slower by the extra
database time the slowdown cost, and names the likely cause from what
pg_stat_monitor records:

| Cause | What the exporter sees |
|---|---|
| **Plan changed** | The query's most-used plan switched between the windows (needs `pgsm_enable_query_plan`). Both plans and the time of the switch are shown. |
| **More rows per call** | Same plan, more rows: the query matches more data, or runs with different parameters. |
| **Cache misses** | The cache hit ratio fell and blocks read from disk per call rose. |
| **More calls** | The query runs much more often: contention under load is likely. |
| None of these | Look at lock waits and wait events (the `activity` and `wait_sampling` modules) and the server's CPU and I/O. When pg_stat_monitor captured no plan for the query (it does not for every statement), the cause says so: run `EXPLAIN` before ruling out a plan change. |

Dashboards and `postgres_exporter` can show that latency rose. The plan
text and the latency histogram are what pg_stat_monitor adds, and they
are what turn "query 42 got slower" into "query 42 switched to a
sequential scan at 14:02".

## Two ways to compare

**Against a baseline in time.** By default, the last hour against the
same hour a day earlier. The exporter keeps per-query sums for every
5-minute slot for `--pgsm.compare-retention` (25h by default), so this
works without Prometheus and survives pg_stat_monitor's short retention.
The sums are in memory; a [history store](history.md) keeps them across
restarts.
Windows end at the last complete 5-minute slot.

To see it on the compose demo, run `docker/regression-demo.sh`: it drops
the primary key that pgbench's account lookup uses, waits for a full
5-minute slot, prints the comparison below, and restores the key.

The exporter reads pg_stat_monitor when Prometheus scrapes `/metrics`
(or the OpenTelemetry push runs), and the comparison shows the data as of
that read. Scrapes must come at least every `pgsm_max_buckets` ×
`pgsm_bucket_time` (10 minutes by default), as for the counters;
otherwise buckets are lost and `pgsm_exporter_missed_buckets_total`
says so.

**Between two releases.** With `--pgsm.compare-by`, the exporter also
keeps per-query totals for the most recent values of a key, such as a
release, and compares two of them:

- `--pgsm.compare-by=application_name` when each release connects with
  its own application name (for example `checkout@v42`). pg_stat_monitor
  keeps one row per application name, so the split is exact.
- `--pgsm.compare-by=comment.release` for an
  [sqlcommenter](https://google.github.io/sqlcommenter/) key, such as
  `/*release='v42'*/`. Needs `pg_stat_monitor.pgsm_extract_comments = on`.
  pg_stat_monitor keeps one row per query, user, database, client and
  application name per bucket, not per comment, and stores the comments
  of the first execution. While two releases run side by side with the
  same application name, a bucket's calls go to whichever release ran
  first in it; once a rollout completes, the split is exact.

Release values live only in the exporter's memory, never in labels:
a new label value per deploy would grow Prometheus's series forever.
`--pgsm.compare-values` (5) bounds how many releases are kept.

## API

```bash
curl -s localhost:9188/api/v1/compare                                # last hour vs a day earlier
curl -s 'localhost:9188/api/v1/compare?window=30m&offset=1h'          # last 30 minutes vs an hour earlier
curl -s 'localhost:9188/api/v1/compare?before=v41&after=v42'          # two releases (--pgsm.compare-by)
curl -s 'localhost:9188/api/v1/compare?datname=app&format=markdown'   # one database, as a Markdown table
curl -s localhost:9188/api/v1/compare/values                         # releases the exporter holds
```

| Parameter | Default | Meaning |
|---|---|---|
| `window` | `1h` | Length of each window, a multiple of 5m |
| `offset` | `24h` | How far back the baseline window is, a multiple of 5m |
| `before`, `after` | | Two values of `--pgsm.compare-by`; replaces `window` and `offset` |
| `datname`, `username` | | Only the queries of this database or user; counts and `limit` apply after the filter |
| `min_calls` | `100` | Calls a query needs in each window for its latency to be judged |
| `factor` | `2` | Latency change that counts as regressed (or improved, 1/factor) |
| `limit` | `20` | Queries returned, regressions first |
| `all` | `false` | Also return unchanged queries |
| `format` | `json` | `markdown` returns the result as a Markdown table, for an incident channel or a ticket |

A query is **regressed** when it has at least `min_calls` in both windows
and its 95th percentile (from pg_stat_monitor's histogram) rose by at
least `factor`. Histogram ranges are about 2.8x apart by default, so when
both windows fall in the same range the mean decides instead. Queries are
**new** or **gone** when they have no calls in one window and at least
`min_calls` in the other.

This is the demo's pgbench lookup after its primary key was dropped at
20:51, comparing 20:55 to 21:00 with 20:45 to 20:50
(`?window=5m&offset=10m`), trimmed:

```json
{
  "mode": "windows",
  "before": {"from": "2026-12-04T20:45:00Z", "to": "2026-12-04T20:50:00Z"},
  "after": {"from": "2026-12-04T20:55:00Z", "to": "2026-12-04T21:00:00Z"},
  "thresholds": {"min_calls": 100, "factor": 2, "limit": 20, "all": false},
  "counts": {"regressed": 2, "new": 0, "improved": 0, "gone": 0, "unchanged": 37},
  "queries": [{
    "queryid": "5409612748292285639", "datname": "postgres", "username": "postgres",
    "status": "regressed",
    "before": {"calls": 4979, "exec_time_seconds": 0.10, "mean_ms": 0.02, "p95_ms": 1,
               "rows_per_call": 1, "cache_hit_ratio": 1,
               "plan": "Index Scan using pgbench_accounts_pkey on pgbench_accounts"},
    "after":  {"calls": 4773, "exec_time_seconds": 21.08, "mean_ms": 4.42, "p95_ms": 10.12,
               "rows_per_call": 1, "cache_hit_ratio": 1,
               "plan": "Seq Scan on pgbench_accounts"},
    "ratio": 10.12, "ratio_of": "p95", "extra_time_seconds": 20.98,
    "plan_changed": true, "plan_changed_at": "2026-12-04T20:51:00Z",
    "cause": "The plan changed at 2026-12-04 20:51 UTC, from \"Index Scan using pgbench_accounts_pkey on pgbench_accounts\" to \"Seq Scan on pgbench_accounts\"."
  }]
}
```

| Status | Meaning |
|---|---|
| 200 | The comparison |
| 400 | A parameter is invalid |
| 404 | Comparison is off (`--pgsm.compare-retention=0`), or `before`/`after` without `--pgsm.compare-by` |
| 422 | The baseline is older than the data held (the exporter started less than `offset + window` ago), or a release is not held |
| 503 | No completed pg_stat_monitor bucket read yet |

The same comparison is the `compare_windows` tool of the
[MCP server](mcp.md), and the [snapshot report](advisors.md) turns the
top regressions into `query.regression` findings.

The Grafana dashboard links here too: the "What got slower than a day
ago, and why" link at the top, and a link on the latency panels' series
that compares that series' database. Both use the dashboard's
`exporter_url` variable, like the Show SQL links.

## Alerting

Alerting stays in Prometheus, which holds weeks of history across
exporter restarts: the mixin's
[`PgStatMonitorQueryLatencyRegression`](runbooks/index.md#pgstatmonitorquerylatencyregression)
alert compares each query's p99 with its own value a day earlier. Its
runbook starts with this API, which says why.

## Memory

The exporter keeps, per 5-minute slot, the busiest `2 × --pgsm.top-n`
queries (at least 100), each about 300 bytes with its histogram: about
9 MB at the defaults for 25 hours. `--pgsm.compare-retention=1h5m` keeps
an hour against the hour before for a fraction of that, and `0` turns
the comparison off. Release totals take about 300 bytes per query and
release.
