# pg_stat_monitor receiver for the OpenTelemetry Collector

`pgstatmonitorreceiver` reads PostgreSQL's
[pg_stat_monitor](https://github.com/percona/pg_stat_monitor) and emits
per-query metrics with the same logic as pgsm_exporter. Documentation:
[OpenTelemetry → Collector receiver](https://naeem-akhter.github.io/pgsm_exporter/opentelemetry/#collector-receiver).

| Status | |
|---|---|
| Stability | alpha: metrics |
| Component type | `pgstatmonitor` |

This directory is its own Go module, so the exporter does not depend on
the Collector libraries.

```bash
cd otelcol && go test -race ./...                  # unit tests
builder --config otelcol/builder-config.yaml       # from the repository root: builds otelcol/build/pgsm-otelcol
```
