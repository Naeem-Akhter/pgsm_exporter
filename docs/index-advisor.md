# Index advisor

The `query.seq_scan` [advisor](advisors.md) says that a busy query reads
a whole table to keep a few rows. The index advisor answers the next
question: which index would help, and does the planner agree?

It plans the query with indexes that do not exist, using the
[hypopg](https://github.com/HypoPG/hypopg) extension, and returns the
`CREATE INDEX` statement with the planner's cost estimate before and
after. **Nothing is created, and the query is never run.**

It is off by default, and needs PostgreSQL 16 or later.

## Example

On the demo stack (`docker compose up -d --build`), `/orders` filters an
unindexed table:

```bash
curl -s localhost:9188/api/v1/queries/2067294986581174999/index
```

```json
{"queryid":"2067294986581174999","datname":"postgres","status":"suggested",
 "reason":"With an index on public.orders (customer_id) the planner's cost estimate drops from 1774 to 41.",
 "index":{"table":"public.orders","columns":["customer_id"],
          "ddl":"CREATE INDEX CONCURRENTLY ON public.orders (customer_id)",
          "estimated_size_bytes":1155072},
 "cost_before":1774,"cost_after":41.3,
 "tried":[{"table":"public.orders","columns":["customer_id"],"cost":41.3,"used":true},
          {"table":"public.orders","columns":["customer_id","status"],"cost":15.63,"used":true},
          {"table":"public.orders","columns":["status"],"cost":1603.05,"used":true}],
 "notes":["Costs are planner estimates for typical parameter values, not a measured speedup. ..."]}
```

The demo's `/search` query has a filtered sequential scan too, but there
the answer is `no_improvement`: every row of the small table has the same
`bid`, so the planner would not use an index on it.

## Setup

Planning a query needs `SELECT` on its tables, which is more than the
exporter's `pg_read_all_stats`. So the advisor has its own role and its
own connection, and the exporter's role stays as it is. In each database
whose queries you want advice on:

```sql
CREATE EXTENSION hypopg;

CREATE ROLE pgsm_index_advisor LOGIN PASSWORD '...';
GRANT USAGE ON SCHEMA shop TO pgsm_index_advisor;
GRANT SELECT ON ALL TABLES IN SCHEMA shop TO pgsm_index_advisor;
-- or, for every table in every database: GRANT pg_read_all_data TO pgsm_index_advisor;
```

hypopg is in the PGDG repositories (`postgresql-18-hypopg`,
`hypopg_18`) and needs no restart.

```bash
export PGSM_EXPORTER_INDEX_ADVISOR_DSN='postgres://pgsm_index_advisor:...@db:5432/postgres'
pgsm_exporter --pg.dsn=...
```

The database in this DSN does not matter: the advisor connects to the
one the query ran in. With
[several servers](configuration.md#several-servers-from-one-exporter),
each target has its own:

```yaml
targets:
  - name: orders
    dsn_file: /run/secrets/orders-dsn
    index_advisor:
      dsn_file: /run/secrets/orders-index-advisor-dsn   # or dsn_env, dsn
```

## Where the advice appears

- `GET /api/v1/queries/{queryid}/index`, as above.
- The [MCP](mcp.md) tool `suggest_index`.
- The [snapshot report](advisors.md): the advice of each
  `query.seq_scan` finding names the index. A finding that no index helps
  is lowered to info. (The findings need plan capture; the API and the
  tool do not.)

| Status | Meaning |
|---|---|
| 200 | `status` is `suggested`, `no_improvement` (candidates were tried, none lowers the estimate enough) or `no_candidate` (no filtered sequential scan that a btree index could answer) |
| 404 | The advisor is off, or the `queryid` is unknown |
| 422 | This query cannot be planned: not a `SELECT`, no privilege on a table, or text that pg_stat_monitor cut off |
| 503 | The advisor cannot work on this server (PostgreSQL below 16, hypopg missing, a superuser role), cannot connect, or ran out of time |

## How it works

1. Plan the query as pg_stat_monitor stores it, with
   `EXPLAIN (GENERIC_PLAN)`, which accepts `$1` in place of values.
2. Take up to three sequential scans that have a filter, and from each
   filter the columns compared with a value: `=`, `= ANY`, `IS NULL`, or
   a range.
3. Build up to eight btree candidates: each column alone, the equality
   columns together (most distinct values first), and those followed by a
   range column.
4. Plan the query again with each one.
5. Propose the cheapest that the planner uses, if it lowers the estimated
   cost by at least 20%. A wider index must save another 5% of the
   original cost to beat a narrower one.

## What it does not do

- **It does not predict time.** Costs are the planner's estimates for
  typical values, in its own unit. Before creating an index, test with
  `EXPLAIN (ANALYZE, BUFFERS)` on real values, and weigh what it costs
  every write to the table.
- **`SELECT` only.** Planning an `UPDATE` or `DELETE` needs the privilege
  to run it, which this role should not have. To find an index for one,
  ask about a `SELECT` with the same `WHERE`.
- **Filters only.** It does not propose indexes for joins, `ORDER BY`,
  `LIKE`, `OR` or expressions such as `lower(email)`, nor partial or
  covering ones.
- **Range filters are often undervalued**, because without the value the
  planner assumes a fixed share of the rows.
- **Not for partitioned tables** yet; the result says when a scan was
  left out.
- One query at a time: it does not weigh an index against the rest of the
  workload, or find existing indexes to drop.

## Safety

- Runs only when someone asks, never on a scrape, one request at a time,
  within `--scrape.timeout`.
- Each request uses a new connection and a read-only transaction. The
  hypothetical indexes exist only in that session.
- Planning takes the same light lock on the tables as a `SELECT`. It
  waits at most half a second for it, so it does not queue behind a
  migration.
- Stored query text is text that some client sent. It is planned only
  after a check that it is a single statement.
- Planning can evaluate functions that the query calls, as it does for
  every query, so the advisor refuses to run as a superuser. Do not give
  its role more than `SELECT`.
