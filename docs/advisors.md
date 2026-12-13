# Advisors and snapshot report

Metrics tell you that something changed; the advisors say what to look
at. They are rules with fixed, documented thresholds, evaluated over the
exporter's own totals (the same numbers as the metrics) and, for the
sequential-scan rule, over the newest captured plan of a few top
queries. They never run SQL of their own beyond those plan lookups.

The snapshot report puts the findings together with the settings,
totals and the ten queries with the most load, in one page you can
attach to a ticket or hand to an assistant.

## Getting the report

`GET /api/v1/report`
:   JSON. Add `?format=markdown` for Markdown.

```bash
curl -s 'localhost:9188/api/v1/report?format=markdown'
```

The [MCP server](mcp.md) offers it as the `snapshot_report` tool: the
Markdown as text and the JSON as structured content. Both are served
with the [query API](query-api.md) (`--web.query-api`, on by default)
and protected the same way.

Example from the demo stack (`docker compose up`), shortened:

```markdown
### WARNING: Frequent query filters a table with a sequential scan

Query `-3528025558187254203` (database `postgres`, user `postgres`). Mean 5.69 ms
over 24 calls; its plan reads all of pgbench_accounts and keeps rows matching
((abalance <> ?) AND (bid = ?)).

**Advice:** An index on the filtered columns may help, if the filter keeps a
small share of the rows. Check with EXPLAIN (ANALYZE, BUFFERS).
```

Numbers are totals since the exporter started tracking each query
(restarting the exporter starts them again, from what pg_stat_monitor
still retains). Query ranking favours recent load, as for the metrics.

## Advisors

Findings are sorted critical, then warning, then info. The advisors look
at the 50 top-ranked queries.

| Advisor | Severity | Fires when |
|---|---|---|
| `query.seq_scan` | warning | One of the 10 top queries with a mean of at least 5 ms over at least 10 calls has a plan with `Seq Scan on t` and a `Filter:`. Needs plan capture. Constants in the filter are shown as `?`. With the [index advisor](index-advisor.md), the advice names an index, or the finding becomes info when none helps. |
| `query.regression` | warning | One of the 5 costliest [regressions](compare.md): at least 100 calls (`--advisor.regression-min-calls`) in the last hour and in the same hour a day earlier (an hour earlier while the exporter holds less than a day), and the p95 (or mean) at least doubled (`--advisor.regression-factor`). The detail names the likely cause. |
| `query.cache_misses` | warning | At least 20% of the query's shared block accesses missed `shared_buffers`, and at least 10,000 blocks (78 MiB) were read. |
| `query.slow_tail` | warning | Over at least 100 calls, the 99th percentile is at least 10 times the mean and at least 100 ms. The percentile is the upper bound of pg_stat_monitor's histogram range that holds it. |
| `query.errors` | warning | At least 10 failed executions and at least 1% of calls (pg_stat_monitor counts failed executions in `calls`). Lists the SQLSTATEs. |
| `query.plan_unstable` | warning | The query's most-used plan changed at least 3 times, or at least 3 distinct plans were seen (constants ignored). |
| `exporter.missed_buckets` | warning | pg_stat_monitor overwrote buckets before the exporter read them. |
| `query.dominant` | info | The top query took at least half of the execution time of all tracked queries, out of at least a minute. |
| `settings.normalized_query` | info | `pg_stat_monitor.pgsm_normalized_query` is off, so query text keeps literal values. |
| `settings.plan_capture` | info | `pg_stat_monitor.pgsm_enable_query_plan` is off, so the plan-based advisors have no data. |
| `exporter.no_data` | info | No successful scrape yet, or pg_stat_monitor is not installed. |

The thresholds are deliberately conservative: a finding should be worth
a person's time. They are constants in `internal/advisor`; if one does
not suit your workload, open an issue with the numbers.

## Cost

Building a report copies the exporter's state under the scrape lock
(microseconds) and looks up at most 10 plans in pg_stat_monitor, each by
`queryid` within `--scrape.timeout`. With the [index advisor](index-advisor.md)
on, it also plans the queries with `query.seq_scan` findings, all of them
together within another `--scrape.timeout`. Lookups are cached like the query
API's. Nothing is computed on scrapes, so the report adds no cost
unless someone asks for it.
