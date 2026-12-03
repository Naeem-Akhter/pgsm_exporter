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

### Plan capture fills pg_stat_monitor's memory

The same run with `pgsm_enable_query_plan = on` reported 180,282 TPS,
faster than no extension at all. It is not faster: pg_stat_monitor stores
a separate entry for every distinct plan text, and the plan text includes
constants (`Index Cond: (aid = 42)`). pgbench sends a new literal on every
call, so the hash table filled within seconds, pg_stat_monitor logged

> Hash table is out of memory and can no longer store queries!

and stopped recording until its buckets rotated. That run was dropped
from the script.

If you enable plan capture, prefer applications that use prepared
statements (their plans show `$1`, not the value), watch the PostgreSQL
log for that warning, and size `pg_stat_monitor.pgsm_max` with headroom.
pgsm_exporter's plan-change metrics fingerprint plans without constants,
so they stay correct; the memory pressure is pg_stat_monitor's.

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
