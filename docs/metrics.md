# Metrics

Metric names follow Prometheus conventions: `pg_stat_monitor_*` for data
from the database, `pgsm_exporter_*` for the exporter itself, counters end
in `_total`, times are in seconds.

The Stability column says how much a metric may change between releases; see the [stability policy](stability.md).

| Metric | Type | Stability | Labels | Meaning |
|---|---|---|---|---|
| `pg_up` | gauge | stable | | 1 if the last scrape reached PostgreSQL |
| `pg_stat_monitor_installed` | gauge | stable | | 1 if the extension exists in the connected database |
| `pg_stat_monitor_info` | gauge | stable | `version` | Extension version; value is always 1 |
| `pg_stat_monitor_bucket_duration_seconds` | gauge | stable | | Length of one bucket (`pgsm_bucket_time`) |
| `pg_stat_monitor_max_buckets` | gauge | stable | | Buckets kept (`pgsm_max_buckets`) |
| `pg_stat_monitor_query_calls_total` | counter | stable | `datname`, `username`, `queryid` | Executions |
| `pg_stat_monitor_query_exec_time_seconds_total` | counter | stable | `datname`, `username`, `queryid` | Execution time |
| `pg_stat_monitor_query_rows_total` | counter | stable | `datname`, `username`, `queryid` | Rows returned or affected |
| `pg_stat_monitor_query_shared_blks_hit_total` | counter | stable | `datname`, `username`, `queryid` | Shared buffer hits |
| `pg_stat_monitor_query_shared_blks_read_total` | counter | stable | `datname`, `username`, `queryid` | Shared blocks read from disk or OS cache |
| `pg_stat_monitor_query_latency_seconds` | histogram | stable | `datname`, `username`, `queryid` | Execution time per call, from pg_stat_monitor's histogram (top `--pgsm.histogram-top-n` queries) |
| `pg_stat_monitor_query_errors_total` | counter | stable | `datname`, `username`, `queryid`, `sqlcode` | Executions that failed with ERROR or worse (top `--pgsm.errors-top-n`) |
| `pg_stat_monitor_errors_total` | counter | stable | `sqlcode` | Failed executions of all queries, by SQLSTATE |
| `pg_stat_monitor_query_plan_changes_total` | counter | beta | `datname`, `username`, `queryid` | Times the query's most-used plan changed from one bucket to the next (see [Plan changes](how-it-works.md#plan-changes)) |
| `pg_stat_monitor_query_plans` | gauge | beta | `datname`, `username`, `queryid` | Distinct plans seen for the query, ignoring constants |
| `pg_stat_monitor_query_plan_capture_enabled` | gauge | beta | | 1 if `pgsm_enable_query_plan` is on; the plan metrics need it |
| `pg_stat_monitor_workload_calls_total` | counter | beta | `datname` + `--pgsm.group-by` fields | Executions of all queries, by application name and/or sqlcommenter keys |
| `pg_stat_monitor_workload_exec_time_seconds_total` | counter | beta | same | Execution time of all queries, by group |
| `pg_stat_monitor_workload_rows_total` | counter | beta | same | Rows returned or affected, by group |
| `pg_stat_monitor_workload_latency_seconds` | histogram | alpha | same | Execution time per call of all queries in the group, from pg_stat_monitor's histogram; the SLI for [latency SLOs](slo.md) |
| `pg_stat_monitor_tracked_workload_groups` | gauge | beta | | Workload groups with their own series (at most `--pgsm.group-by-limit`) |
| `pg_stat_monitor_comments_capture_enabled` | gauge | beta | | 1 if `pgsm_extract_comments` is on; `comment.<key>` grouping needs it |
| `pg_stat_monitor_tracked_query_errors` | gauge | stable | | (query, SQLSTATE) pairs held in memory, before the top-N cut |
| `pg_stat_monitor_tracked_queries` | gauge | stable | | Queries held in memory, before the top-N cut |
| `pg_stat_monitor_last_bucket_timestamp_seconds` | gauge | stable | | Start time of the newest bucket counted |
| `pgsm_exporter_last_scrape_duration_seconds` | gauge | stable | | Duration of the last scrape |
| `pgsm_exporter_scrape_errors_total` | counter | stable | `stage` | Scrape errors by stage: `ping`, `version`, `settings`, `buckets` |
| `pgsm_exporter_missed_buckets_total` | counter | stable | | Buckets overwritten before the exporter read them (see [Data loss](how-it-works.md#data-loss-window)) |
| `pgsm_exporter_store_rows_written_total` | counter | alpha | | Rows added to the [history store](history.md); the `pgsm_exporter_store_*` metrics exist only with `--store.postgres-dsn` |
| `pgsm_exporter_store_rows_dropped_total` | counter | alpha | | Rows lost because the store was down or slow for too long, or refused them |
| `pgsm_exporter_store_errors_total` | counter | alpha | `operation` | Failed store operations: `init`, `write`, `query_text`, `restore`, `expire` |
| `pgsm_exporter_store_queued_rows` | gauge | alpha | | Rows waiting to be written |
| `pgsm_exporter_store_last_write_timestamp_seconds` | gauge | alpha | | When the store last accepted a batch |
| `pgsm_exporter_build_info` | gauge | stable | `version`, `revision`, `branch`, `goversion`, `goos`, `goarch`, `tags` | Build information; value is always 1 |

## Useful queries

```promql
# Top 10 queries by load (execution seconds per second)
topk(10, rate(pg_stat_monitor_query_exec_time_seconds_total[5m]))

# 99th percentile time per call, per query
histogram_quantile(0.99,
  sum by (datname, username, queryid, le) (rate(pg_stat_monitor_query_latency_seconds_bucket[5m])))

# Errors per second by SQLSTATE
sum by (sqlcode) (rate(pg_stat_monitor_errors_total[5m]))

# Queries whose plan changed in the last hour
increase(pg_stat_monitor_query_plan_changes_total[1h]) > 0

# Database time per route (needs --pgsm.group-by=comment.route)
sum by (route) (rate(pg_stat_monitor_workload_exec_time_seconds_total[5m]))
```

Use rate windows of several minutes: the counters move once per
pg_stat_monitor bucket (60 s by default).
