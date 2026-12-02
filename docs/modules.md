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
