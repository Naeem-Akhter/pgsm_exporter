# Monitoring mixin

The alerts, recording rules and Grafana dashboard come from a
[monitoring mixin](https://monitoring.mixins.dev/) in
[`mixin/`](https://github.com/Naeem-Akhter/pgsm_exporter/tree/main/mixin),
so you can adapt them to your labels instead of editing YAML by hand.

| File | Generated from | Used by |
|---|---|---|
| `docs/alerts.yml` | `mixin/alerts.libsonnet` | Prometheus `rule_files`, Helm `PrometheusRule` |
| `docs/rules.yml` | `mixin/rules.libsonnet` | Prometheus `rule_files`, Helm `PrometheusRule` |
| `docker/grafana/dashboards/pgsm.json` | `mixin/dashboards/pgsm.json` + `dashboards.libsonnet` | Grafana (any Prometheus data source) |

## Use it with your own labels

```jsonnet
// my-pgsm.jsonnet
local pgsm = (import 'github.com/Naeem-Akhter/pgsm_exporter/mixin/mixin.libsonnet') + {
  _config+:: {
    pgsmSelector: 'job="pgsm"',        // only this exporter's series
    instanceLabels: 'cluster, instance', // what identifies one server
    lockWaitSeconds: 120,
    // querySource: 'pg_stat_statements',  // servers without pg_stat_monitor
  },
};
{
  'alerts.yml': std.manifestYamlDoc(pgsm.prometheusAlerts),
  'rules.yml': std.manifestYamlDoc(pgsm.prometheusRules),
  'pgsm.json': std.manifestJsonEx(pgsm.grafanaDashboards['pgsm.json'], '  '),
}
```

```bash
jb install github.com/Naeem-Akhter/pgsm_exporter/mixin@main
jsonnet -J vendor -m out -S my-pgsm.jsonnet
```

All settings are in
[`config.libsonnet`](https://github.com/Naeem-Akhter/pgsm_exporter/blob/main/mixin/config.libsonnet):
selector, instance labels, runbook URL, and the thresholds of every
alert.

## Recording rules

| Rule | Meaning |
|---|---|
| `pgsm:query_exec_time_seconds:rate5m` | Execution seconds per second, per query |
| `pgsm:query_latency_seconds:p50_5m`, `p95_5m`, `p99_5m` | Per-query latency percentiles |
| `pgsm:errors:rate5m` | Failed statements per second, by SQLSTATE |
| `pgsm:wait_sampling_active_sessions:rate5m` | Average active sessions by wait event type (wait_sampling module) |
| `pgsm:slo_errors:ratio_rate5m` … `ratio_rate3d` | Per latency SLO (`slo` label): share of statements over the threshold; only with `_config.slos`, see [Latency SLOs](slo.md) |
| `pgsm:slo_error_budget_remaining:ratio` | Per latency SLO: share of the error budget left over the SLO window |

The percentile rules are the costly part of the dashboard; recording
them keeps panels fast over long time ranges.

## Changing the project's rules or dashboard

Edit the `.libsonnet` files, or the dashboard in Grafana and export it
over `mixin/dashboards/pgsm.json`, then regenerate and commit:

```bash
make -C mixin
```

CI fails when the generated files are out of date, runs `promtool test
rules` on them, and installs the Helm chart's `PrometheusRule`.
