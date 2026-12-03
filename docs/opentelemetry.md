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
