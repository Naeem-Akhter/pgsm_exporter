# Benchmarks

Two questions: what does pg_stat_monitor cost the database, and what
does the exporter cost on top? Both scripts are in the repository, so
you can rerun them on your own hardware, which is the only result that
really counts for you.

## Database overhead

`bench/overhead.sh` starts a fresh PostgreSQL 18 container per
configuration, limited to 4 CPUs, loads a pgbench database (scale 20,
which fits in `shared_buffers`), warms up, then runs pgbench's
select-only script with 8 clients for 60 s, three times. Select-only is
the worst case for statistics extensions: the statement is so cheap that
per-statement bookkeeping is a large share of its cost.

Results from 3 December 2026 (Apple M3 Pro, Docker Desktop, PostgreSQL
18, pg_stat_monitor 2.4.1;
[raw data](https://github.com/Naeem-Akhter/pgsm_exporter/blob/main/bench/results/20261203T091555Z.csv)):

| Configuration | Median TPS | vs no extension | Runs (TPS) |
|---|---:|---:|---|
| No extension | 161,436 | | 163,349 / 160,843 / 161,436 |
| pg_stat_statements | 137,982 | −14.5% | 136,618 / 152,236 / 137,982 |
| pg_stat_monitor | 137,125 | −15.1% | 140,473 / 137,125 / 136,093 |
| pg_stat_monitor + pgsm_exporter scraping every 5 s | 133,977 | −17.0% | 129,624 / 136,771 / 133,977 |

What this says:

- pg_stat_monitor costs about the same as pg_stat_statements on this
  worst-case workload; the difference is inside the run-to-run noise.
  Real statements do more work each, so the relative cost is smaller.
- The exporter, scraping three times more often than usual, cost about
  2% more here, within the noise between runs. Each scrape reads only
  completed buckets, and the activity module was on.
- A laptop running Docker is a noisy place to benchmark; treat
  differences under ±5% as noise.

### Plan capture and pg_stat_monitor's shared memory

The same run with `pgsm_enable_query_plan = on` reported 180,282 TPS,
faster than no extension at all. That is pg_stat_monitor's expected
behavior when its shared memory is full, not a speed-up: it stores a
separate entry for every distinct plan text, the plan text includes
constants (`Index Cond: (aid = 42)`), and pgbench sends a new literal on
every call. The hash table filled within seconds, pg_stat_monitor logged

> Hash table is out of memory and can no longer store queries!

and, as designed, stopped recording new entries until its buckets
rotated. That run was dropped from the script, because it no longer
measures the same work.

Know this before enabling plan capture. The remedies are the ones
pg_stat_monitor gives: normalize the queries, or give it more shared
memory (`pg_stat_monitor.pgsm_max`, in MB, restart needed), and watch
the PostgreSQL log for that warning.

**What helps, and what does not** (pgbench select-only, 4 clients,
10 s, plan capture on, pg_stat_monitor 2.4.1):

| Setting | Entries for the one query | Calls recorded | Hash table full? |
|---|---:|---:|---|
| Literal values | 74,190 | 190,074 | Yes |
| Literal values, `pgsm_normalized_query = on` | 74,190 | 189,088 | Yes |
| Prepared statements (`pgbench -M prepared`) | 21 | 934,470 | No |

So "normalize the queries" has to happen in the application for plan
capture: `pg_stat_monitor.pgsm_normalized_query = on` replaces
constants in the *query text* with `$1`, but not in the *plan text*, so
on its own it does not stop the growth. Parameterized (prepared)
statements do: after five custom plans per connection, PostgreSQL
switches to a generic plan whose text says `$1`. For applications that
send literal values, size `pgsm_max` with plenty of headroom for the
number of distinct plans per bucket, or leave plan capture off.

The same holds for statements inside functions. With
`pgsm_normalized_query = on`, `pgsm_track = all` and plan capture on,
30 calls of each of these gave:

| Statement | Top level | Query text in pg_stat_monitor | Entries (plans) |
|---|---|---|---:|
| `SELECT v FROM t WHERE id = 1` … `= 30` | yes | `SELECT v FROM t WHERE id = $1` | 30 |
| `EXECUTE format('… id = %s', x)` in PL/pgSQL (literal in the text) | no | `SELECT v FROM t WHERE id = $1` | 30 |
| `SELECT v INTO r FROM t WHERE id = x` in PL/pgSQL (static SQL) | no | `SELECT v FROM t WHERE id = x` | 6 |

Query text is normalized at both levels; plan text keeps the constant
at both levels. What decides the number of entries is whether the value
reaches the planner as a literal or as a parameter: PL/pgSQL's static
SQL passes variables as parameters and caches the plan (five custom
plans, then a generic one), like a prepared statement.

`pgsm_normalized_query = on` is still worth turning on for another
reason: the [query API](query-api.md) then shows `$1` instead of the
application's literal values.

pgsm_exporter's plan-change metrics fingerprint plans without constants,
so they stay correct either way; the memory pressure is
pg_stat_monitor's.

## Exporter cost per scrape

`go test -run '^$' -bench Collect -benchmem ./internal/collector` measures
the exporter's own work for one scrape (no SQL): adding a new bucket in
which every tracked query ran, ranking, and building the metrics.

| Tracked queries | Time per scrape | Memory per scrape |
|---:|---:|---:|
| 100 | 0.13 ms | 0.19 MB |
| 1,000 | 0.40 ms | 0.45 MB |
| 10,000 | 3.4 ms | 3.1 MB |

Apple M3 Pro, Go 1.27. The SQL against pg_stat_monitor dominates a real
scrape; `pgsm_exporter_last_scrape_duration_seconds` shows the total.
