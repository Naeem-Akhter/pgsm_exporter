# Alerts and runbooks

The rules are in [`alerts.yml`](../alerts.yml), with recording rules in
[`rules.yml`](../rules.yml) (load both with `rule_files`), generated from
the [monitoring mixin](../mixin.md) and unit-tested with `promtool` in
`docs/alerts_test.yml`. Each alert's `runbook_url` points to its section
here. Tune thresholds and `for` durations to your workload.

## PgsmExporterPostgresDown

**Meaning.** `pg_up == 0` for 2 minutes: the exporter cannot connect.

**Impact.** No new query statistics. After `pgsm_max_buckets ×
pgsm_bucket_time` (10 minutes by default), pg_stat_monitor starts
overwriting buckets that were never read; see
[PgStatMonitorMissedBuckets](#pgstatmonitormissedbuckets).

**Diagnose.** Check the exporter log (`journalctl -u pgsm-exporter`, or the
container log) for the connection error. Typical causes: PostgreSQL down,
`pg_hba.conf` rejecting the exporter's host, an expired password, or
`max_connections` reached.

**Fix.** Restore connectivity. The exporter reconnects on its own.

## PgStatMonitorNotInstalled

**Meaning.** The exporter reaches PostgreSQL, but `pg_stat_monitor` is not
created in the database the DSN points to.

**Diagnose.** `SELECT * FROM pg_extension WHERE extname = 'pg_stat_monitor';`
in that database, and `SHOW shared_preload_libraries;`.

**Fix.** Add `pg_stat_monitor` to `shared_preload_libraries` (restart
needed) and run `CREATE EXTENSION pg_stat_monitor;` in the DSN's database.
A restored or recreated database loses the extension.

## PgStatMonitorMissedBuckets

**Meaning.** pg_stat_monitor overwrote buckets before the exporter read
them; their statistics are lost and counters undercount for that period.

**Diagnose.** Look for exporter downtime, scrape errors
(`pgsm_exporter_scrape_errors_total`), or a scrape interval longer than
the retention window. Compare `pg_stat_monitor_bucket_duration_seconds ×
pg_stat_monitor_max_buckets` with the outage.

**Fix.** Keep the exporter up (systemd restarts it; in Kubernetes use a
liveness probe on `/-/healthy`). If outages longer than the window are
expected, for example during upgrades, raise `pgsm_max_buckets` (costs
shared memory, restart needed).

## PgStatMonitorQueryLatencyRegression

**Meaning.** A query's p99 is more than 3× its own p99 a day earlier. It
ran at least 0.1 times per second in both windows and takes at least 1%
of the instance's execution time, so the slowdown costs real database
time. The factor and floors are mixin settings
(`latencyRegressionFactor`, `minCallsPerSecond`,
`latencyRegressionMinShare`).

**Diagnose.**

1. Ask the exporter what changed: `GET /api/v1/compare?window=1h&offset=24h`
   (or the `compare_windows` MCP tool). It lists the queries that got
   slower, costliest first, with the likely cause:
    - **plan changed**, with both plans and when it switched;
    - **rows per call rose** with the same plan: more data, or other
      parameters;
    - **cache hit ratio fell**: more reads from disk per call;
    - **calls rose**: contention under load;
    - none of these: look at lock waits and wait events (the `activity`
      and `wait_sampling` modules) and the server's CPU and I/O.
2. Get the SQL and newest plan: `GET /api/v1/queries/<queryid>` (or "Show
   SQL" in Grafana).
3. If a deploy is suspected and the application tags its release
   (`application_name` or an sqlcommenter key, with `--pgsm.compare-by`),
   compare the two releases: `GET /api/v1/compare?before=<old>&after=<new>`.

**Fix.** Depends on the cause: `ANALYZE` the tables in `relations` (stale
statistics often flip a plan), add or restore an index, or fix the
application change. If the regression is expected (more data per call),
raise the threshold for that query.

## PgStatMonitorPlanChangeSlower

**Meaning.** A query's most-used plan changed in the last hour and its p99
at least doubled compared with an hour earlier. Needs
`pg_stat_monitor.pgsm_enable_query_plan = on`.

**Diagnose.**

```sql
SELECT bucket_start_time, calls, mean_exec_time, query_plan
FROM pg_stat_monitor
WHERE queryid = <queryid>
ORDER BY bucket_start_time;
```

Compare the old and new plans: a sequential scan replacing an index scan,
a different join order, or a generic plan replacing custom plans for a
prepared statement. Check `pg_stat_user_tables.last_analyze` for the
tables involved, and whether an index was dropped or became invalid.

**Fix.** `ANALYZE` the tables; raise their statistics target for skewed
columns (`ALTER TABLE ... ALTER COLUMN ... SET STATISTICS`); for prepared
statements, consider `plan_cache_mode`. Restore a dropped index.

## PgStatMonitorErrorRate

**Meaning.** More than one statement per second fails with the same
SQLSTATE for 10 minutes.

**Diagnose.** Find the failing queries:
`topk(10, rate(pg_stat_monitor_query_errors_total{sqlcode="<code>"}[5m]))`,
then their SQL through the query API. Common codes: `57014` statement
timeout, `23505` unique violation, `42P01` undefined table (a deploy
ahead of its migration), `53300` too many connections.

**Fix.** Usually in the application or its deploy; the SQLSTATE and the
query text tell which.

## PgStatMonitorDeadlocks

**Meaning.** At least one deadlock (`40P01`) in 15 minutes.

**Diagnose.** The server log has the details of each deadlock
(`log_lock_waits = on` helps further). Find the queries involved with
`pg_stat_monitor_query_errors_total{sqlcode="40P01"}`.

**Fix.** Make transactions take locks in a consistent order, keep them
short, and retry on `40P01` in the application.

## PgLocksBlockedTooLong

**Meaning.** With `--collector.activity`: a session has waited more than a
minute for a lock held by sessions running (or last running) query
`blocking_queryid`.

**Impact.** The waiting sessions are stuck; with a connection pool, a
pile-up can exhaust connections and take the application down.

**Diagnose.**

1. `GET /api/v1/queries/<blocking_queryid>` for the blocker's SQL.
2. If `blocking_state` is `idle in transaction`, the application holds a
   transaction open without working in it. Find the sessions:

    ```sql
    SELECT pid, usename, application_name, client_addr,
           now() - xact_start AS xact_age, query
    FROM pg_stat_activity
    WHERE state = 'idle in transaction' ORDER BY xact_start;
    ```

3. If it is `active`, a long statement (often DDL or a bulk update) holds
   the lock: `SELECT * FROM pg_locks WHERE NOT granted;` shows what the
   waiters want.

**Fix.** Short term: end the blocking session with
`SELECT pg_terminate_backend(<pid>);` if it is safe. Long term: set
`idle_in_transaction_session_timeout`, give DDL a `lock_timeout`, and keep
transactions short in the application.

## PgTransactionIDWraparoundRisk

**Meaning.** With `--collector.health`: a database has rows with
transaction IDs over a billion transactions old. PostgreSQL must freeze
them before the 32-bit counter wraps; near 2 billion it stops accepting
writes to protect the data.

**Diagnose.** Autovacuum freezes rows on its own, so something is
stopping it. In the affected database:

```sql
-- Tables holding the oldest IDs
SELECT relname, age(relfrozenxid) FROM pg_class
WHERE relkind IN ('r', 'm', 't') ORDER BY 2 DESC LIMIT 10;
-- What can hold the horizon back
SELECT pid, state, xact_start, backend_xmin FROM pg_stat_activity
WHERE backend_xmin IS NOT NULL ORDER BY age(backend_xmin) DESC LIMIT 5;
SELECT slot_name, xmin, catalog_xmin FROM pg_replication_slots;
SELECT gid, prepared FROM pg_prepared_xacts;
```

Long transactions, abandoned replication slots and forgotten prepared
transactions are the usual causes.

**Fix.** Remove the blocker, then `VACUUM (FREEZE, VERBOSE)` the oldest
tables. Make sure autovacuum is on and not throttled too hard for the
write rate.

## PgConnectionsNearMax

**Meaning.** With `--collector.health`: more than 90% of
`max_connections` are in use for 10 minutes. New connections will soon
fail with `53300 too many connections`.

**Diagnose.** Who holds them:
`SELECT usename, application_name, state, count(*) FROM pg_stat_activity
GROUP BY 1, 2, 3 ORDER BY 4 DESC;`. Many `idle` connections point to
oversized application pools; many `idle in transaction` to an
application bug.

**Fix.** Put a connection pooler (PgBouncer) in front, shrink
application pools, set `idle_in_transaction_session_timeout`. Raising
`max_connections` costs memory per connection; prefer pooling.


## PgStatMonitorLatencySLOFastBurn

Generated only for the latency SLOs you configure in the mixin
(`_config.slos`); see [Latency SLOs](../slo.md).

**Meaning.** The SLO's statements are slower than its threshold often
enough to spend 2% of a 30-day error budget in an hour, or 5% in six
hours (burn rate 14.4 or 6, the
[SRE workbook](https://sre.google/workbook/alerting-on-slos/) values).
Both a long and a short window must agree, so the alert stops soon after
the problem does.

**Diagnose.** Find which statements in the workload got slow: open
`/api/v1/compare` (the last hour against the same hour a day earlier) or
ask the `compare_windows` MCP tool; a plan change, more rows per call or
more disk reads is named as the cause. On the dashboard, the "Latency
SLOs" row shows the burn rate per SLO, and the per-query p99 panels show
which `queryid` moved. Check `PgStatMonitorPlanChangeSlower` and
`PgLocksBlockedTooLong` for the same period.

**Fix.** Depends on the cause: an index or `ANALYZE` for a plan change,
the deploy that changed the query, or the session holding a lock. If the
threshold no longer matches what users need, change the SLO rather than
silencing the alert.

## PgStatMonitorLatencySLOSlowBurn

**Meaning.** The SLO spends its error budget faster than the window
allows (10% of it in a day, or in three days at burn rate 1). Nobody
needs to be woken up, but at this rate the SLO will be missed.

**Diagnose.** As for the fast burn, over longer windows: compare the last
day with the week before (`/api/v1/compare?window=24h&offset=7d` within
`--pgsm.compare-retention`, or the dashboard). Slow burns are usually
data growth, a creeping plan change or a new caller of the route.

**Fix.** Plan the work (an index, a rewrite, a partition) before the
budget runs out; `pgsm:slo_error_budget_remaining:ratio` shows how much
time is left.

## PgStatMonitorLatencySLONoTraffic

**Meaning.** The SLO's selector has matched no statements for an hour.
Its burn-rate alerts cannot fire, so the SLO is reporting nothing, not
success.

**Diagnose.** Check `pg_stat_monitor_workload_latency_seconds_count` for
the labels the SLO selects. Common causes: the route or application was
renamed; the workload moved under `__other__` because
`--pgsm.group-by-limit` was reached (see
`pg_stat_monitor_tracked_workload_groups`); `--pgsm.group-by` or
`pgsm_extract_comments` was turned off; or, for a `source: 'query'` SLO,
the `queryid` changed after a major upgrade or a schema change. A
route that is legitimately idle at night also fires this; raise its
`for` or drop the alert for that SLO.

**Fix.** Update the SLO's selector, raise `--pgsm.group-by-limit`, or
turn the setting back on.
