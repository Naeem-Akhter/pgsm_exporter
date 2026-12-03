# pgsm_exporter

A Prometheus exporter for [pg_stat_monitor](https://github.com/percona/pg_stat_monitor),
Percona's query-performance extension for PostgreSQL, written in Go.

General PostgreSQL exporters read `pg_stat_statements`, which keeps a mean
and a standard deviation per query. pg_stat_monitor keeps much more, and
pgsm_exporter turns it into Prometheus metrics with bounded cardinality:

| Question | pg_stat_monitor data | Metric |
|---|---|---|
| What is the p99 of this query? | `resp_calls` latency histogram | `pg_stat_monitor_query_latency_seconds` |
| Which statements fail, and with what SQLSTATE? | `elevel`, `sqlcode` | `pg_stat_monitor_query_errors_total` |
| Did this query change plan right before it got slower? | `query_plan` | `pg_stat_monitor_query_plan_changes_total` |
| Which service or route causes the load? | `application_name`, sqlcommenter `comments` | `pg_stat_monitor_workload_*` |
| What is the SQL behind this `queryid`? | `query`, `relations` | [Query API](query-api.md) |
| What should I look at first? | all of the above | [Advisors and snapshot report](advisors.md) |

It runs next to a general exporter such as
[postgres_exporter](https://github.com/prometheus-community/postgres_exporter),
not instead of it: server health (replication, vacuum, connections) is
that exporter's job.

![Grafana dashboard](dashboard.png)

Next: [Getting started](getting-started.md).
