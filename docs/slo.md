# Latency SLOs

Declare "99% of `/checkout` statements finish within 250 ms over 28 days"
in the [monitoring mixin](mixin.md), and get recording rules,
multi-window burn-rate alerts and a dashboard row for it. The same SLO is
also generated as a [Sloth](https://sloth.dev) spec and a
[Pyrra](https://github.com/pyrra-dev/pyrra) resource, for teams that run
one of those already.

## Why the database can measure this

pg_stat_monitor counts every statement in a latency histogram on the
server (`resp_calls`). The exporter adds those counts up per workload
group into `pg_stat_monitor_workload_latency_seconds`, so "statements at
or under the threshold" and "all statements" are two exact counters: a
real good/total ratio, with no client changes and no sampling.
pg_stat_statements only keeps a mean and a standard deviation, which
cannot give that ratio.

## Workload, not queryid

An SLO is defined on a workload: the `--pgsm.group-by` labels, such as
`application_name` or an [sqlcommenter](https://google.github.io/sqlcommenter/)
key like `route`. A `queryid` changes after a major upgrade, a schema
change or a rewritten query; an SLO keyed on it silently stops matching
anything and looks perfect. A route survives all of those. Per-query SLOs
are available (`source: 'query'`) for the cases where one statement is
the contract, and the `PgStatMonitorLatencySLONoTraffic` alert tells you
when any SLO's selector stops matching.

## Set it up

1. Run the exporter with the workload labels the SLO will select on, and
   let pg_stat_monitor keep comments if you use sqlcommenter keys:

    ```bash
    pgsm_exporter --pgsm.group-by=application_name,comment.route
    ```

    ```sql
    ALTER SYSTEM SET pg_stat_monitor.pgsm_extract_comments = on;
    SELECT pg_reload_conf();
    ```

2. Tell the mixin your server's histogram settings and your SLOs:

    ```jsonnet
    // my-pgsm.jsonnet
    local pgsm = (import 'github.com/Naeem-Akhter/pgsm_exporter/mixin/mixin.libsonnet') + {
      _config+:: {
        pgsmSelector: 'job="pgsm"',
        // SHOW pg_stat_monitor.pgsm_histogram_min / _max / _buckets
        pgsmHistogram: { min: 1, max: 100000, buckets: 20 },
        slos: [{
          name: 'checkout-latency',
          selector: 'route="/checkout"',
          threshold: 0.178827,  // seconds: a histogram edge, see below
          target: 0.99,
          window: '28d',
          labels: { team: 'orders' },
        }],
      },
    };
    {
      'alerts.yml': std.manifestYamlDoc(pgsm.prometheusAlerts),
      'rules.yml': std.manifestYamlDoc(pgsm.prometheusRules),
      'sloth.yml': std.manifestYamlDoc(pgsm.slothSpecs),
      'pyrra.yml': std.manifestYamlStream(pgsm.pyrraSpecs),
    }
    ```

    ```bash
    jsonnet -J vendor -m out -S my-pgsm.jsonnet
    ```

    Load `alerts.yml` and `rules.yml` into Prometheus, or use `sloth.yml`
    or `pyrra.yml` with those tools instead (not both: each generates its
    own rules and alerts).

| Field | Default | Meaning |
|---|---|---|
| `name` | | The `slo` label on every rule and alert |
| `selector` | | Label matchers on the histogram, such as `route="/checkout"` or `application_name="billing", datname="shop"` |
| `threshold` | | Seconds; a statement at or under it is good. Must be a histogram edge |
| `target` | | Good ratio over the window, such as `0.99` |
| `window` | `28d` | The SLO window, for the error budget |
| `source` | `workload` | `workload` (`pg_stat_monitor_workload_latency_seconds`) or `query` (`pg_stat_monitor_query_latency_seconds`; select a `queryid`) |
| `labels` | `{}` | Extra labels on the alerts and specs, such as a team for routing |
| `description` | | Shown in the Sloth and Pyrra specs |

The SLI sums every series the selector matches, across instances and
databases, so one SLO covers a workload wherever it runs. Add `instance`,
`target` or `datname` to the selector to narrow it.

## The threshold must be a histogram edge

pg_stat_monitor only knows how many statements fell in each latency
range, not where inside the range. A threshold between two edges would
have to guess, and the guess moves the good ratio without anyone
noticing. So the mixin computes the edges from `pgsmHistogram` the way
pg_stat_monitor does, and the build fails when a threshold is not one of
them:

```text
SLO checkout-latency: threshold 0.25 s is not a pg_stat_monitor histogram edge
for pgsm_histogram_min=1, _max=100000, _buckets=20. Nearest edges:
0.178827 s and 0.317226 s.
```

The edges are also the `le` labels of the histogram on `/metrics`, and
`SELECT range()` lists them in milliseconds. With the defaults (1 ms to
100 s in 20 ranges) they are coarse: 101 ms, 179 ms, 317 ms, 563 ms. For
tighter thresholds, narrow the range on the server, as the demo does
(`pgsm_histogram_max = 10000`, `pgsm_histogram_buckets = 50` gives 210,
252 and 303 ms); `sloHistogramEdges` in the mixin lists the edges for
your settings:

```bash
jsonnet -e '((import "mixin.libsonnet") + {_config+:: {pgsmHistogram: {min: 1, max: 10000, buckets: 50}}}).sloHistogramEdges'
```

The `le` values need Prometheus 3, which stores them in one canonical
form (`10.0`, `0.252174`).

## What gets generated

For each SLO:

| Rule | Meaning |
|---|---|
| `pgsm:slo_errors:ratio_rate5m`, `30m`, `1h`, `2h`, `6h`, `1d`, `3d` | Share of statements over the threshold in each window |
| `pgsm:slo_good:rate5m`, `pgsm:slo_total:rate5m` | Good and total statements per second |
| `pgsm:slo_objective:ratio` | The target, for dashboards |
| `pgsm:slo_error_budget_remaining:ratio` | Share of the budget left over the window: 1 untouched, 0 spent, negative overspent |

| Alert | Severity | Fires when |
|---|---|---|
| [`PgStatMonitorLatencySLOFastBurn`](runbooks/index.md#pgstatmonitorlatencyslofastburn) | critical | Burn rate above 14.4 over 1h and 5m, or above 6 over 6h and 30m |
| [`PgStatMonitorLatencySLOSlowBurn`](runbooks/index.md#pgstatmonitorlatencysloslowburn) | warning | Burn rate above 3 over 1d and 2h, or above 1 over 3d and 6h |
| [`PgStatMonitorLatencySLONoTraffic`](runbooks/index.md#pgstatmonitorlatencyslonotraffic) | info | The selector matched no statements for an hour |

The burn rates and window pairs are the
[SRE workbook's](https://sre.google/workbook/alerting-on-slos/)
multi-window, multi-burn-rate alerts for a 30-day window; the long window
catches a real burn, the short one makes the alert stop soon after the
burn does. pg_stat_monitor's counters move once per bucket (60 s by
default), so the 5m window holds about five data points.

The dashboard's collapsed "Latency SLOs" row shows the error budget left,
the 1h burn rate and the good ratio against the objective for every SLO.

## Try it in the demo

The compose demo ships one SLO (`mixin/demo-slo.libsonnet`): 99% of
`/checkout` statements within 252 ms. `/checkout` is a `pg_sleep(0.2)`,
so it meets the SLO. Make it slower and watch the budget burn:

```bash
CHECKOUT_SLEEP=0.3 docker compose up -d workload
```

Within a few minutes `pgsm:slo_errors:ratio_rate5m` reaches 1, and
`PgStatMonitorLatencySLOFastBurn` fires once more than 14.4% of the last
hour is slow: about 9 minutes, sooner on a fresh demo whose Prometheus
holds less than an hour. See it on http://localhost:9090/alerts and in
the dashboard's "Latency SLOs" row. Set it back with
`docker compose up -d workload`.

The generated files for the demo SLO are in `docs/slo/`: the Prometheus
rules ([`demo-rules.yml`](slo/demo-rules.yml), unit-tested with promtool
in `demo-rules_test.yml`), the [Sloth spec](slo/sloth.yml) and the
[Pyrra resource](slo/pyrra.yml).
