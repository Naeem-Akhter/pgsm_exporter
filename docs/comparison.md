# Compared with other tools

pgsm_exporter is deliberately narrow: query-level data that only
pg_stat_monitor has, in the Prometheus and Grafana stack you already run.

| Tool | Query data | Where pgsm_exporter fits |
|---|---|---|
| [postgres_exporter](https://github.com/prometheus-community/postgres_exporter) | pg_stat_statements (optional collector) | Run both: it covers server health, pgsm_exporter covers per-query latency distributions, errors, plans and attribution. |
| [pg_exporter](https://github.com/pgsty/pg_exporter), [pgwatch](https://github.com/cybertec-postgresql/pgwatch) | pg_stat_statements, SQL-defined metrics | Same split: broad catalogs vs pg_stat_monitor depth. |
| [Percona PMM](https://www.percona.com/software/pmm) | pg_stat_monitor via Query Analytics | PMM needs its own server and ClickHouse. pgsm_exporter brings histograms and plan alerts into a plain Prometheus stack, and can run beside PMM. For the history of every query, an optional [store](history.md) writes to PostgreSQL, TimescaleDB or ClickHouse. |
| [OpenTelemetry postgresqlreceiver](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/receiver/postgresqlreceiver) | pg_stat_statements top queries, as log events | No pg_stat_monitor input. pgsm_exporter can [push OTLP](opentelemetry.md), and has a receiver of its own. |
| pganalyze, Datadog DBM, EDB PEM | pgss, logs, EXPLAIN, vendor extensions | Commercial products with their own UI; pgsm_exporter is the open, Prometheus-native option. |

What pgsm_exporter does **not** do: server health metrics, a pgBouncer
collector, or a UI of its own. Metrics are stored by Prometheus; the
[history store](history.md) is a database you run, and optional.
