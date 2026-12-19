# Query history store

Prometheus holds the top queries only, and the [comparison](compare.md)
lives in the exporter's memory. With a history store the exporter also
writes **every** query of **every** completed bucket to a database, for
as long as you want: PostgreSQL, with or without TimescaleDB, or
[ClickHouse](#clickhouse). Grafana or SQL can then answer what the
metrics cannot: how a query outside the top N behaved last month.

It is off by default, and without it nothing changes. The level of the
flags is beta; the tables are alpha.

## Set it up

Use a database on another server than the one you monitor, so the history
survives when that server is in trouble, and so writing it does not show
up in its statistics.

```sql
CREATE ROLE pgsm_history LOGIN PASSWORD 'secret';
CREATE DATABASE pgsm_history;
\c pgsm_history
CREATE EXTENSION IF NOT EXISTS timescaledb;   -- optional, see below
CREATE SCHEMA pgsm AUTHORIZATION pgsm_history;
```

```bash
PGSM_EXPORTER_DSN='postgres://pgsm_exporter:secret@orders-db:5432/postgres' \
PGSM_EXPORTER_STORE_POSTGRES_DSN='postgres://pgsm_history:secret@history-db:5432/pgsm_history' \
pgsm_exporter --store.target=orders
```

The exporter creates its tables on first use. `--check` also checks the
store. The role on the monitored server still needs `pg_read_all_stats`
only; the store has a connection and a role of its own.

`--store.target` names the server in the store, because several exporters
can share one. Give each server its own name: rows of two servers under
one name would be taken for the same data. With `--config.targets` the
targets' names are used instead.

| Flag | Default | Meaning |
|---|---|---|
| `--store.postgres-dsn` | (none) | Where to write; env `PGSM_EXPORTER_STORE_POSTGRES_DSN` |
| `--store.clickhouse-url` | (none) | Or write to ClickHouse; env `PGSM_EXPORTER_STORE_CLICKHOUSE_URL` |
| `--store.target` | (none) | Name of the `--pg.dsn` server; env `PGSM_EXPORTER_STORE_TARGET` |
| `--store.retention` | `720h` (30 days) | Delete older history; `0` keeps it forever |
| `--store.query-text` | `false` | Also store the SQL text |

In the Helm chart, set the variables in `extraEnv`, the DSN or URL from a Secret,
and the other flags in `extraArgs`.

**Query text** can contain literal values, for example when
`pg_stat_monitor.pgsm_normalized_query` is off, so storing it is a switch
of its own. Protect the store like the database logs.

## Plain PostgreSQL or TimescaleDB

Both work, with the same tables. Where the
[TimescaleDB](https://github.com/timescale/timescaledb) extension exists
when the tables are created, the history table becomes a hypertable with a
chunk per day:

| | PostgreSQL 14 or later | TimescaleDB (Apache 2 edition) | TimescaleDB (Community edition) |
|---|---|---|---|
| Old history is removed by | `DELETE` | dropping chunks | dropping chunks |
| Compression | no | no | chunks older than 2 days |

Retention runs once an hour in the exporter. With TimescaleDB it removes
whole chunks, so up to a day more is kept. CI tests TimescaleDB 2.32.

Expect one row per query that ran in a bucket: 500 active queries and
1-minute buckets make up to 720,000 rows a day.

## ClickHouse

ClickHouse suits many servers and long retention. PostgreSQL is enough
for a few servers, and one thing less to run if you don't have ClickHouse
already.

```sql
CREATE DATABASE pgsm;
CREATE USER pgsm_history IDENTIFIED BY 'secret';
GRANT SELECT, INSERT, CREATE TABLE, ALTER DELETE ON pgsm.* TO pgsm_history;
```

```bash
PGSM_EXPORTER_DSN='postgres://pgsm_exporter:secret@orders-db:5432/postgres' \
PGSM_EXPORTER_STORE_CLICKHOUSE_URL='https://pgsm_history:secret@clickhouse:8443/pgsm' \
pgsm_exporter --store.target=orders
```

It uses ClickHouse's HTTP interface (port 8123, or 8443 with TLS).
Percent-encode special characters in the password. All other flags work
as for PostgreSQL. CI tests ClickHouse 26.3 and 26.11. What differs:

- The tables are in the database of the URL (`pgsm` if it names none), not
  in a schema. `latency_bounds` is a column of `query_buckets`.
- ClickHouse has no unique keys. The exporter skips rows that are stored
  already, and the table is a `ReplacingMergeTree`, which removes any
  duplicate when it merges data. Add `FINAL` after the table name where a
  duplicate would matter, and always for `query_texts`.
- Retention drops whole weeks, so up to a week more is kept.
- The exporter creates only missing tables. On a cluster, create both
  yourself with a `ReplicatedReplacingMergeTree` engine, the columns and
  `ORDER BY` from [the source](https://github.com/Naeem-Akhter/pgsm_exporter/blob/main/internal/store/clickhouse.go),
  and `PARTITION BY toMonday(bucket_start)`, which retention relies on.
  This setup is not tested.

```sql
-- The 10 queries with the most execution time last week
SELECT b.datname, b.queryid, sum(b.calls) AS n,
       sum(b.exec_time_seconds) AS seconds, 1000 * seconds / n AS mean_ms,
       left(any(t.query), 80) AS text
FROM pgsm.query_buckets AS b FINAL
LEFT JOIN (SELECT * FROM pgsm.query_texts FINAL) AS t
    ON t.target = b.target AND t.datname = b.datname AND t.queryid = b.queryid
WHERE b.target = 'orders' AND b.bucket_start > now() - INTERVAL 7 DAY
GROUP BY b.datname, b.queryid
ORDER BY seconds DESC
LIMIT 10;

-- Share of one query's calls that took longer than 100 ms, by hour
SELECT toStartOfHour(bucket_start) AS hour,
       sumIf(n, lower >= 0.1) / sum(n) AS slow
FROM pgsm.query_buckets FINAL
ARRAY JOIN latency_counts AS n, arrayPushFront(arrayPopBack(latency_bounds), 0) AS lower
WHERE target = 'orders' AND queryid = 153335716861287082
GROUP BY hour ORDER BY hour;
```

## Tables

These are the PostgreSQL tables; ClickHouse has the same columns, except
as noted above.


| Table | One row per | Contents |
|---|---|---|
| `pgsm.query_buckets` | target, database, user, query, bucket | calls, execution time, rows, blocks, latency histogram |
| `pgsm.query_texts` | target, database, query | SQL text, with `--store.query-text` |
| `pgsm.latency_bounds` | histogram settings | upper bounds in seconds of `latency_counts` |

Buckets without any execution of a query have no row for it.

```sql
-- The 10 queries with the most execution time last week
SELECT b.datname, b.queryid, sum(calls) AS calls,
       sum(exec_time_seconds) AS seconds,
       1000 * sum(exec_time_seconds) / sum(calls) AS mean_ms,
       left(min(t.query), 80) AS query
FROM pgsm.query_buckets b
LEFT JOIN pgsm.query_texts t USING (target, datname, queryid)
WHERE target = 'orders' AND bucket_start > now() - interval '7 days'
GROUP BY b.datname, b.queryid
ORDER BY seconds DESC
LIMIT 10;

-- Mean time per call of one query, by day
SELECT date_trunc('day', bucket_start) AS day, sum(calls) AS calls,
       1000 * sum(exec_time_seconds) / sum(calls) AS mean_ms
FROM pgsm.query_buckets
WHERE target = 'orders' AND queryid = 153335716861287082
GROUP BY day ORDER BY day;

-- Share of its calls that took longer than 100 ms, by hour. The bounds
-- rarely fall on round numbers: this counts the ranges that start there
-- or later.
SELECT date_trunc('hour', b.bucket_start) AS hour,
       sum(r.n) FILTER (WHERE r.lower >= 0.1) / sum(r.n) AS slow
FROM pgsm.query_buckets b
JOIN pgsm.latency_bounds l ON l.id = b.latency_bounds_id
CROSS JOIN LATERAL (
    SELECT n, coalesce(l.bounds[i - 1], 0) AS lower
    FROM unnest(b.latency_counts) WITH ORDINALITY AS u(n, i)
) r
WHERE b.target = 'orders' AND b.queryid = 153335716861287082
GROUP BY hour ORDER BY hour;
```

In Grafana, add the store as a PostgreSQL data source, use a read-only
role, and replace the time condition with `$__timeFilter(bucket_start)`.

## When the store is down

The store is never in the way of a scrape. Rows go to a queue in memory
and are written in the background:

- While the store is down or slow, the exporter keeps retrying. The queue
  holds 100,000 rows; beyond that the oldest are dropped and counted.
- A failed write is repeated, and writing a bucket again changes nothing. After a restart the exporter writes the buckets that
  pg_stat_monitor still retains again, which fills a short gap.
- On shutdown it spends up to 5 seconds writing what is queued.

| Metric | Meaning |
|---|---|
| `pgsm_exporter_store_rows_written_total` | Rows added |
| `pgsm_exporter_store_rows_dropped_total` | Rows lost: alert when this increases |
| `pgsm_exporter_store_errors_total{operation}` | Failed operations: `init`, `write`, `query_text`, `restore`, `expire` |
| `pgsm_exporter_store_queued_rows` | Rows waiting |
| `pgsm_exporter_store_last_write_timestamp_seconds` | Last successful write |

## After a restart

The exporter reloads the last `--pgsm.compare-retention` (25 hours) from
the store, so `/api/v1/compare` and the MCP server can compare with
yesterday right away. The comparison by release (`--pgsm.compare-by`) is
not stored and starts over. Prometheus counters start at zero, as after
any restart.
