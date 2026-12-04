# OpenTelemetry

Besides serving `/metrics` for Prometheus to scrape, pgsm_exporter can
push the same metrics over OTLP/HTTP to an OpenTelemetry Collector or
any backend that accepts OTLP (Grafana Cloud, Elastic, Datadog, New
Relic, Honeycomb and others).

```bash
pgsm_exporter --otlp.endpoint=http://otel-collector:4318/v1/metrics --otlp.interval=30s
```

- The endpoint is the full metrics URL. Headers (for example an API key),
  TLS and timeouts follow the standard
  [`OTEL_EXPORTER_OTLP_*` environment variables](https://opentelemetry.io/docs/specs/otel/protocol/exporter/),
  such as `OTEL_EXPORTER_OTLP_HEADERS="api-key=..."`.
- Push runs alongside `/metrics`; you can use either or both.
- On shutdown the exporter pushes once more, so the last data is sent.

## What arrives

The push reads the exporter's own Prometheus registry through the
OpenTelemetry Prometheus bridge, so names, labels and values are the
ones documented under [Metrics](metrics.md):

| Prometheus type | OTLP data point |
|---|---|
| counter (`..._total`) | Sum, monotonic, cumulative temporality |
| gauge | Gauge |
| histogram (`pg_stat_monitor_query_latency_seconds`) | Histogram with the same explicit bounds |

Labels become data point attributes. The resource carries
`service.name=pgsm_exporter`, `service.version` and
`db.system=postgresql`. Add your own resource attributes (cluster,
environment) with `OTEL_RESOURCE_ATTRIBUTES`.

## Try it with a Collector

[`docker/otel/collector.yml`](https://github.com/Naeem-Akhter/pgsm_exporter/blob/main/docker/otel/collector.yml)
receives OTLP/HTTP and logs a summary of each batch. With the demo stack
running:

```bash
docker run -d --name otel-collector --network pgsm_exporter_default \
  -v "$PWD/docker/otel/collector.yml:/etc/otelcol-contrib/config.yaml:ro" \
  otel/opentelemetry-collector-contrib:0.135.0
docker run -d --name pgsm-otlp --network pgsm_exporter_default \
  -e PGSM_EXPORTER_DSN=postgres://pgsm_exporter:pgsm_exporter@postgres:5432/postgres \
  ghcr.io/naeem-akhter/pgsm_exporter:latest \
  --otlp.endpoint=http://otel-collector:4318/v1/metrics --otlp.interval=10s
docker logs -f otel-collector   # "metrics": 63, "data points": 338 per push in our test
```

Replace the `debug` exporter in that file with your backend's exporter
to send the data on.

## Push interval

Keep `--otlp.interval` well below `pgsm_bucket_time × pgsm_max_buckets`
(10 minutes by default), like a scrape interval: each push also reads new
pg_stat_monitor buckets. When both Prometheus and OTLP read, each read
sees the same totals; a bucket is still counted only once.

## Collector receiver

If you run an OpenTelemetry Collector anyway, you can skip the exporter
process: the `pgstatmonitor` receiver reads pg_stat_monitor from inside
the Collector, with the same bucket logic as the exporter (each
completed bucket counted once, bounded number of queries).

It lives in [`otelcol/`](https://github.com/Naeem-Akhter/pgsm_exporter/tree/main/otelcol),
a separate Go module, so you add it to a Collector built with the
[OpenTelemetry Collector Builder](https://opentelemetry.io/docs/collector/custom-collector/)
(ocb). The repository's manifest builds `pgsm-otelcol`, a small
distribution with the receiver, the OTLP receiver and exporters, and the
debug exporter:

```bash
go install go.opentelemetry.io/collector/cmd/builder@v0.166.0
builder --config otelcol/builder-config.yaml        # writes otelcol/build/pgsm-otelcol
PGSM_DSN='postgres://pgsm_exporter:...@db:5432/postgres' OTLP_ENDPOINT=http://backend:4318 \
  otelcol/build/pgsm-otelcol --config otelcol/config.example.yaml
```

### Configuration

```yaml
receivers:
  pgstatmonitor:
    dsn: ${env:PGSM_DSN}      # opaque: never logged
    collection_interval: 30s  # well within pgsm_max_buckets × pgsm_bucket_time
    top_n: 50                 # queries with series of their own
    histogram_top_n: 20       # of those, queries with a latency histogram
    idle_timeout: 1h          # forget queries idle this long
    rank_half_life: 15m       # rank by recent load; 0 = total since start
```

`timeout` (default: the collection interval) bounds each scrape's SQL.
Use the same least-privilege role as the exporter (`pg_read_all_stats`).

### Metrics

| Metric | Type | Unit | Attributes |
|---|---|---|---|
| `postgresql.query.calls` | Sum | `{call}` | `db.namespace`, `postgresql.user`, `postgresql.query.id` |
| `postgresql.query.exec_time` | Sum | `s` | same |
| `postgresql.query.rows` | Sum | `{row}` | same |
| `postgresql.query.shared_blocks.hit`, `.read` | Sum | `{block}` | same |
| `postgresql.query.plan_changes` | Sum | `{change}` | same |
| `postgresql.query.duration` | Histogram | `s` | same; top `histogram_top_n` queries |
| `postgresql.query.errors` | Sum | `{execution}` | same, plus `db.response.status_code` (SQLSTATE) |
| `postgresql.errors` | Sum | `{execution}` | `db.response.status_code` |
| `pg_stat_monitor.tracked_queries` | Gauge | `{query}` | |
| `pg_stat_monitor.missed_buckets` | Sum | `{bucket}` | |

Sums are cumulative and monotonic from the receiver's start.
`postgresql.query.calls` includes failed executions, as pg_stat_monitor
counts them. Resource attributes: `db.system.name=postgresql`,
`server.address`, `server.port`, `pg_stat_monitor.version`. Names follow
the OpenTelemetry database semantic conventions where one exists
(`db.namespace`, `db.response.status_code`).

The receiver does not include the exporter's workload metrics
(`--pgsm.group-by`), optional modules, query API or MCP server; use the
exporter for those.

Status: alpha. The plan is to propose it to
[opentelemetry-collector-contrib](https://github.com/open-telemetry/opentelemetry-collector-contrib)
once its metric names have settled.
