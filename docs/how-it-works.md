# How it works

## Buckets become counters

pg_stat_monitor does not keep running totals as pg_stat_statements does. It
stores statistics per time bucket (`pgsm_bucket_time`, 60 s by default) and
keeps the last `pgsm_max_buckets` (10 by default). Prometheus counters must
only go up, so the exporter keeps its own totals:

1. Each scrape reads only buckets marked `bucket_done` that started after the
   newest bucket already counted.
2. It adds them to in-memory totals per `(datname, username, queryid)`.
3. It exports the totals as counters.

A completed bucket never changes, so each one is counted exactly once.
Scrapes are serialized, so two concurrent scrapes cannot count a bucket
twice. If a read fails, the totals are exported unchanged and the same
buckets are read on the next scrape.

Consequences:

- Counters reset when the exporter restarts (Prometheus handles that like
  any counter reset); `pg_stat_monitor_reset()` and PostgreSQL restarts do
  not reset them.
- All time arithmetic (eviction, ranking, missed buckets) uses the
  database's bucket timestamps, so clock skew does not matter.

## Data loss window

pg_stat_monitor holds `pgsm_max_buckets × pgsm_bucket_time` of history (10
minutes by default). If the exporter cannot read for longer, the
overwritten buckets are gone. The exporter detects this from the database
clock and adds the number of lost buckets to
`pgsm_exporter_missed_buckets_total`. See the
[runbook](runbooks/index.md#pgstatmonitormissedbuckets).

## Cardinality

Labels are only `datname`, `username`, `queryid` (plus `sqlcode` on errors,
`le` on histograms). SQL text is never a label: it is served by the
[query API](query-api.md) instead. pg_stat_monitor also splits rows by
client IP, application, plan and top-level flag; the exporter sums those
away, except that application name and sqlcommenter keys can be kept, on
separate workload metrics without `queryid`, with `--pgsm.group-by`.

## Which queries are exported

The top-N cuts rank queries by recent execution time: each query's time
counts half as much after every `--pgsm.rank-half-life` (15 minutes by
default). A new expensive query reaches the dashboard within minutes.
Queries already exported keep their place unless a challenger has 25% more
recent load, so series do not flap. A query that leaves the top N keeps its
totals in memory, so its counters continue without a reset if it returns.
Totals are dropped after `--pgsm.idle-timeout` without activity.

## Plan changes

With `pgsm_enable_query_plan = on`, pg_stat_monitor stores the plan each
execution used. Its `planid` hashes the plan text including constants, so
`Index Cond: (id = 42)` and `(id = 43)` get different `planid`s for the same
plan. The exporter fingerprints the plan text with numbers and quoted
strings removed instead, picks the plan with the most calls in each
bucket, and counts a change when it differs from the previous bucket's.

!!! note
    pg_stat_monitor stores one entry per distinct plan text, constants
    included. When its shared memory is full it stops recording new
    entries until buckets rotate, which is its expected behavior.
    Normalize the queries (prepared statements; `pgsm_normalized_query`
    covers query text, not plan text) or raise `pgsm_max`; see
    [Benchmarks](benchmarks.md#plan-capture-and-pg_stat_monitors-shared-memory).

## Workload attribution

ORMs using [sqlcommenter](https://google.github.io/sqlcommenter/) append
tags such as `/*route='%2Forders'*/` to each statement. With
`pgsm_extract_comments = on`, pg_stat_monitor keeps them, and
`--pgsm.group-by=application_name,comment.route` exports load per value.
Groups are admitted first come, first served up to `--pgsm.group-by-limit`;
later groups are counted under `__other__`, so a counter never moves
between series.
