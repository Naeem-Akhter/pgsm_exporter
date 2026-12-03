# Optional modules

The core reads pg_stat_monitor only. Optional modules read other
statistics sources, keyed by the same `queryid` where possible, so you can
go from "this query is slow" to "it is blocked by that one" without
leaving one dashboard.

## How modules work

- Each module is off until you pass `--collector.<module>`; module options
  are `--collector.<module>.<option>`.
- On every scrape a module first checks whether it can run (an extension
  installed, a setting on). If not, `pgsm_exporter_module_available` is 0,
  the exporter logs why once, and the rest of the scrape carries on.
- Each module has its own timeout (`--scrape.timeout`), duration and error
  counter, so a slow or failing module is visible and does not hide the
  core metrics.

| Metric | Meaning |
|---|---|
| `pgsm_exporter_module_enabled{module}` | Switched on with `--collector.<module>` |
| `pgsm_exporter_module_available{module}` | An enabled module can run against this database |
| `pgsm_exporter_module_scrape_duration_seconds{module}` | Duration of its last scrape |
| `pgsm_exporter_module_scrape_errors_total{module}` | Failed scrapes |

## activity

Reads `pg_stat_activity`, `pg_locks` and `pg_blocking_pids()`; the
`pg_read_all_stats` role is enough.

| Metric | Labels | Meaning |
|---|---|---|
| `pg_stat_activity_sessions` | `datname`, `state`, `wait_event_type` | Client sessions (the exporter's own excluded) |
| `pg_stat_activity_query_sessions` | `datname`, `queryid`, `state`, `wait_event_type` | Non-idle sessions per query; the top `--collector.activity.top-n` (20) |
| `pg_locks_blocked_sessions` | `datname`, `blocking_queryid`, `blocking_state` | Sessions waiting for a lock held by sessions running that query; top N |
| `pg_locks_blocked_max_wait_seconds` | same | Longest current wait among them |

**Joining with pg_stat_monitor.** `queryid` here is PostgreSQL's
`query_id`, the same value as pg_stat_monitor's `queryid` (an integration
test checks this), so the [query API](query-api.md) shows the SQL behind a
`blocking_queryid`. It needs `compute_query_id = auto` or `on`;
pg_stat_monitor turns it on under `auto`. With `off` the module reports
itself unavailable.

**Reading the blocking metrics.** A blocked session is attributed to the
sessions directly blocking it. The blocker's query is the one it runs now
or, when `blocking_state="idle in transaction"`, the one it ran last,
which need not be the statement that took the lock. An idle transaction
holding locks is the classic cause: an application began a transaction
and stopped talking to the database. See the
[PgLocksBlockedTooLong runbook](runbooks/index.md#pglocksblockedtoolong).

Sessions waiting for a lock taken while their statement is parsed (for
example on a table another session locked) have no query id yet; they
count in `pg_stat_activity_sessions` but not per query.

`pg_blocking_pids()` takes the lock manager's locks briefly, so the module
calls it only for sessions already waiting on a lock.

```promql
# Who is blocking whom
sum by (blocking_queryid, blocking_state) (pg_locks_blocked_sessions)

# What active sessions are waiting on
sum by (wait_event_type) (pg_stat_activity_sessions{state="active"})
```

## wait_sampling

Reads `pg_wait_sampling_profile` from
[pg_wait_sampling](https://github.com/postgrespro/pg_wait_sampling)
(PostgreSQL License, packaged in the PGDG repositories). It needs the
library preloaded and the extension created in the exporter's database:

```ini
shared_preload_libraries = 'pg_stat_monitor,pg_wait_sampling'
```

```sql
CREATE EXTENSION pg_wait_sampling;   -- SELECT on its views is granted to PUBLIC
```

| Metric | Labels | Meaning |
|---|---|---|
| `pg_wait_sampling_seconds_total` | `event_type`, `event` | Time spent per wait event, estimated as samples × `profile_period` |
| `pg_wait_sampling_query_seconds_total` | `queryid`, `event_type` | Time per query and wait event type; the top `--collector.wait_sampling.top-n` (20) queries by time |
| `pg_wait_sampling_profile_period_seconds` | | Time one sample stands for |

**Average active sessions.** pg_wait_sampling's worker samples every
process every `profile_period` (10 ms by default). Samples × period is
time, so `rate()` of these counters is the average number of sessions in
that state, the view Oracle calls ASH. A running process is reported as
`event_type="CPU", event="CPU"`. Idle waits are left out, since they would
dominate otherwise: background processes in their main loop
(`event_type="Activity"`), the checkpointer pausing on purpose to spread
its writes (`CheckpointWriteDelay`), and client sessions waiting for their next
statement (`ClientRead` outside any query). `ClientRead` inside a query,
as in `COPY FROM STDIN`, is kept.

```promql
# Average active sessions by wait event type
sum by (event_type) (rate(pg_wait_sampling_seconds_total[5m]))

# Where one query spends its time: CPU, I/O, locks, ...
sum by (event_type) (rate(pg_wait_sampling_query_seconds_total{queryid="<id>"}[5m]))
```

**Joining with pg_stat_monitor.** With `pg_wait_sampling.profile_queries`
at its default (`top`), the profile's `queryid` is PostgreSQL's
`query_id`, which is pg_stat_monitor's `queryid`; an integration test
checks this with a sleeping query.

**Counters.** The profile is cumulative until someone calls
`pg_wait_sampling_reset_profile()`. The exporter adds each row's
increase to its own totals (the first read only sets the baseline), so a
reset does not reset the exported counters, and history from before the
exporter started does not appear as a spike. Queries without new samples
for an hour are dropped from memory.

## pg_stat_statements

For servers where pg_stat_monitor is not available (most managed
services offer only pg_stat_statements), or next to it.

```ini
shared_preload_libraries = 'pg_stat_statements'   # or 'pg_stat_monitor,pg_stat_statements'
```

```sql
CREATE EXTENSION pg_stat_statements;
```

| Metric | Labels | Meaning |
|---|---|---|
| `pg_stat_statements_query_calls_total` | `datname`, `username`, `queryid` | Executions; the top `--collector.pg_stat_statements.top-n` (50) queries by execution time |
| `pg_stat_statements_query_exec_time_seconds_total` | same | Execution time |
| `pg_stat_statements_query_rows_total` | same | Rows returned or affected |
| `pg_stat_statements_query_shared_blks_hit_total`, `_read_total` | same | Shared buffer hits and reads |
| `pg_stat_statements_tracked_queries` | | Queries held in memory before the top-N cut |
| `pg_stat_statements_dealloc` | | Entries evicted because `pg_stat_statements.max` was reached; rising means it is too small |
| `pg_stat_statements_stats_reset_timestamp_seconds` | | Last full `pg_stat_statements_reset()` |

**Same shape as the core.** The metrics have the suffixes and labels of
`pg_stat_monitor_query_*`, and the same `queryid`: both extensions use
PostgreSQL's `query_id`, which an integration test checks. With
`querySource: 'pg_stat_statements'` in the [mixin](mixin.md), the
dashboard's counter panels and the `pgsm:query_exec_time_seconds:rate5m`
rule read them instead. Latency percentiles, errors by SQLSTATE, plan
changes and workload attribution exist only in pg_stat_monitor.

**Counters.** pg_stat_statements' counters are cumulative, but they drop
when someone calls `pg_stat_statements_reset()` and when an entry is
evicted and later comes back. The module adds each entry's increase to
its own totals: the first read only sets the baseline, a full reset
(`stats_reset` changed) or an entry whose calls went down counts all of
its current values as new. So `rate()` stays correct across both.
Statements nested in functions are summed with their top-level entry.
The module reads `pg_stat_statements(false)`, without query text, which
is cheaper and needs only `pg_read_all_stats`.

## custom

Your own SQL as metrics, for what the built-in collectors do not cover:
a replication slot, a business table, another extension's view. It plays
the role of custom probes in commercial consoles.

```bash
pgsm_exporter --collector.custom --collector.custom.config=custom-queries.yml
```

```yaml
queries:
  - name: replication_slots              # for logs and the "query" label
    sql: |
      SELECT slot_name, pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn) AS retained_bytes
      FROM pg_replication_slots WHERE NOT pg_is_in_recovery()
    labels: [slot_name]                  # columns that become labels (as text)
    metrics:
      - column: retained_bytes           # numeric column
        name: custom_replication_slot_retained_wal_bytes
        type: gauge                      # or counter
        help: WAL the slot keeps on disk.
    requires_extension: ""               # skip unless this extension is created
    min_server_version: 0                # skip below this server_version_num, e.g. 160000
    max_series: 100                      # rows kept per scrape (default 100)
    timeout: 2s                          # statement_timeout (default 2s)
```

A complete example with four queries is
[`custom-queries.example.yml`](custom-queries.example.yml); CI runs it
against a real server.

**Safety.** Each query runs in a `READ ONLY` transaction with `SET LOCAL
statement_timeout`, as the exporter's least-privilege role: it can
neither change data nor run away. Metric names may not use the
exporter's own prefixes (`pgsm_exporter_`, `pg_stat_monitor_`,
`pg_stat_statements_`, ...), so a custom query cannot shadow a built-in
metric. Unknown keys in the file are errors, and a bad file stops the
exporter at startup instead of quietly exporting nothing.

**Cardinality.** Rows past `max_series`, and rows repeating a label set,
are dropped and counted in `pgsm_exporter_custom_series_dropped_total`.
Rows where a metric column is NULL are skipped.

| Self-metric | Meaning |
|---|---|
| `pgsm_exporter_custom_query_up{query}` | 1 if the query ran this scrape, 0 if it failed; absent when skipped for its requirements |
| `pgsm_exporter_custom_query_errors_total{query}` | Failed runs |
| `pgsm_exporter_custom_series_dropped_total{query}` | Rows dropped for `max_series` or duplicate labels |

## health

A curated set of server metrics, so a small setup can run this one
exporter. It deliberately stays small; for a full catalog run
[postgres_exporter](https://github.com/prometheus-community/postgres_exporter)
next to it. Everything is read in one read-only transaction with
`pg_read_all_stats`.

| Metric | Labels | Meaning |
|---|---|---|
| `pg_in_recovery` | | 1 on a standby |
| `pg_postmaster_start_time_seconds` | | Server start time |
| `pg_connections`, `pg_connections_max` | | Client connections and `max_connections` |
| `pg_autovacuum_workers_running` | | Autovacuum workers now |
| `pg_stat_database_xact_commit_total`, `_xact_rollback_total` | `datname` | Transactions |
| `pg_stat_database_blks_hit_total`, `_blks_read_total` | `datname` | Cache hits and reads |
| `pg_stat_database_temp_bytes_total` | `datname` | Temporary file writes (work_mem spills) |
| `pg_stat_database_deadlocks_total`, `_conflicts_total` | `datname` | Deadlocks, recovery conflicts |
| `pg_database_size_bytes` | `datname` | Disk space |
| `pg_database_frozen_xid_age` | `datname` | Transaction ID age, for wraparound |
| `pg_checkpoints_timed_total`, `pg_checkpoints_requested_total` | | Checkpoints by cause (`pg_stat_checkpointer` on 17+, `pg_stat_bgwriter` before) |
| `pg_checkpoint_write_seconds_total`, `pg_checkpoint_sync_seconds_total`, `pg_checkpoint_buffers_written_total` | | Checkpoint work |
| `pg_replication_replay_lag_seconds`, `pg_replication_replay_lag_bytes` | `application_name`, `state` | On a primary, per standby |
| `pg_replication_replay_delay_seconds` | | On a standby: time since the last replayed commit |
| `pg_table_dead_tuples` | `schemaname`, `relname` | The `--collector.health.tables-top-n` (10) tables with most dead tuples, in the connected database |

```promql
# Cache hit ratio per database
sum by (datname) (rate(pg_stat_database_blks_hit_total[5m]))
  / sum by (datname) (rate(pg_stat_database_blks_hit_total[5m]) + rate(pg_stat_database_blks_read_total[5m]))

# Requested checkpoints: max_wal_size too small for the write rate
rate(pg_checkpoints_requested_total[1h])
```

Alerts: [PgTransactionIDWraparoundRisk](runbooks/index.md#pgtransactionidwraparoundrisk)
and [PgConnectionsNearMax](runbooks/index.md#pgconnectionsnearmax). Custom
queries may not reuse these metric names.
