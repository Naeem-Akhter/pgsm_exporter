# Changelog

All notable changes are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/). Metric and flag names are part
of the public interface.

## v0.9.0 (2026-12-19)

### Added
- Optional query history store: `--store.postgres-dsn` writes every
  query's statistics per bucket to a PostgreSQL or TimescaleDB database,
  or `--store.clickhouse-url` to ClickHouse, with `--store.retention`
  (30 days) and, only if asked for, the SQL text
  (`--store.query-text`). It never delays a scrape, and after a restart
  the comparison history is reloaded from it. Off by default.
- A signed APT repository for Debian and Ubuntu, on the documentation
  site under `/apt`: `apt install pgsm-exporter`, and upgrades with the
  rest of the system.
- The Helm chart is published to
  `oci://ghcr.io/naeem-akhter/charts/pgsm-exporter` and signed with
  cosign, so installing it no longer needs a clone of the repository.
  Chart 0.5.1 installs exporter 0.9.0.
- `--check` checks the connection, pg_stat_monitor, the role's privileges
  and the settings that the other flags depend on, says how to fix what is
  missing, and exits with status 1 if the exporter would not work.

## v0.8.0 (2026-12-15)

### Added
- Index advisor (`docs/index-advisor.md`): for a `SELECT` that filters a
  table with a sequential scan, proposes a btree index with the planner's
  cost estimate before and after, using hypopg and
  `EXPLAIN (GENERIC_PLAN)`. Nothing is created and the query is not run.
  Off by default; `--advisor.index-dsn` (or `index_advisor` per target)
  gives it its own connection. PostgreSQL 16 or later. Served as
  `/api/v1/queries/{queryid}/index` and the `suggest_index` MCP tool, and
  used by the snapshot report's `query.seq_scan` findings.
- The demo has an `orders` table and query for it, and its PostgreSQL
  image includes hypopg.
- Several servers from one exporter: `--config.targets` names servers in
  a YAML file (`dsn_file`, `dsn_env` or `dsn` each), and every series of
  a server gets a `target` label. `/metrics?target=<name>` serves one
  target, and the query API takes `?target=`. Targets are gathered
  concurrently, so a server that is down costs a scrape one
  `--scrape.timeout`.
- MCP with several servers: `--web.mcp` now works with
  `--config.targets`. A `list_targets` tool lists the servers, the other
  tools require a `target`, and reports and comparisons (JSON `target`,
  Markdown title) name the server they are about.
- Helm chart 0.5.0: `targets` lists several servers, each with its DSN in
  an existing Secret. The Kubernetes docs show how to watch every
  instance of a CloudNativePG cluster, replicas included.
- Dashboard: a Target list to show one server, some or all; legends and
  links name the target.
- `compose.multi-target.yaml`: the demo with PostgreSQL 18 and 14, both
  watched by one exporter.
- `--pgsm.refresh-interval` (1m): completed buckets are also read in the
  background between scrapes, so a gap in scrapes no longer loses
  buckets. `0` keeps reading only on scrape.
- `/api/v1/compare?format=markdown` returns the comparison as a Markdown
  table, like `/api/v1/report` (#38).
- `datname` and `username` filters on `/api/v1/compare` and the
  `compare_windows` MCP tool; counts and `limit` apply after the filter
  (#39).
- `--advisor.regression-min-calls` and `--advisor.regression-factor` set
  the thresholds of the snapshot report's `query.regression` findings
  (#40).
- `docker/regression-demo.sh` drops the demo's primary key, waits for a
  full 5-minute slot, shows the plan-change regression and restores the
  key (#41).
- The Grafana dashboard links to the comparison: a dashboard link, and a
  per-database link on the latency panels (#42).
- Latency SLOs with burn-rate alerts (`docs/slo.md`). Declare SLOs in the
  mixin's `_config.slos` (workload selector, threshold, target, window)
  to get `pgsm:slo_*` recording rules, the
  `PgStatMonitorLatencySLOFastBurn`, `...SlowBurn` and `...NoTraffic`
  alerts (SRE workbook multi-window, multi-burn-rate), a Sloth spec
  (`slothSpecs`) and Pyrra resources (`pyrraSpecs`). The mixin build
  fails when a threshold is not a pg_stat_monitor histogram edge, and
  names the nearest edges. The compose demo has a `/checkout` SLO, and
  `CHECKOUT_SLEEP=0.3` burns its budget.
- `pg_stat_monitor_workload_latency_seconds` (alpha): pg_stat_monitor's
  latency histogram per `--pgsm.group-by` group, the SLI for workload
  SLOs. It adds one series per histogram range to each workload group.
- Dashboard: a collapsed "Latency SLOs" row with error budget remaining,
  burn rate and good ratio per SLO.
- Charm: `compare-by` option (`--pgsm.compare-by`), so a Juju
  deployment can compare queries between releases. The charm blocks with
  a message on a value the exporter would reject.

### Changed
- The mixin's `instanceLabels` default is `instance, target`, so alerts
  judge each target of a multi-target exporter on its own. Without
  `--config.targets` the rules give the same results as before.
- Latency histogram `le` labels are now the exact decimal of
  pg_stat_monitor's range edges (`0.002445`, not
  `0.0024449999999999997`), so rules can select a bucket by its `le`.
  Affected `le` values start new series once, after the upgrade;
  `histogram_quantile` over a window that spans the upgrade can be off
  for that window.

### Security
- Build with Go 1.27.5 and golang.org/x/net 0.64.0, which fix
  vulnerabilities govulncheck found in `net/http`, `encoding/json` and
  `mime/multipart`.

## v0.7.0 (2026-12-05)

### Added
- Metric stability policy (`docs/stability.md`): every metric is stable,
  beta, alpha or deprecated, listed with its labels in `metrics.lock`.
  A unit test fails when the metrics and `metrics.lock` differ, and a
  pull request check fails when a stable or beta metric is removed,
  relabelled or demoted without being deprecated first. The metrics
  tables show each metric's level.
- Query comparison: `/api/v1/compare` and the `compare_windows` MCP tool
  compare every tracked query between the last hour and the same hour a
  day earlier (`window`, `offset`), rank the ones that got slower by the
  extra execution time it cost, and name the likely cause: a plan change
  (both plans and when it switched), more rows per call, more reads from
  disk, or more calls. The exporter keeps per-query sums per 5-minute
  slot for `--pgsm.compare-retention` (25h; 0 disables) and the recent
  history of each query's plan.
- Release comparison: `--pgsm.compare-by=application_name` or
  `comment.<key>` (an sqlcommenter key such as `release`) and
  `/api/v1/compare?before=v41&after=v42`. Releases are kept in memory
  (`--pgsm.compare-values`, 5), never as labels;
  `/api/v1/compare/values` lists them.
- `query.regression` advisor: the snapshot report lists the costliest
  regressions with their cause.
- Helm chart 0.4.0: `config.compareRetention`, `config.compareBy`.

### Changed
- `PgStatMonitorQueryLatencyRegression` now also needs the query to have
  run at least `minCallsPerSecond` a day earlier and to take at least 1%
  of the instance's execution time (`latencyRegressionMinShare`), so a
  rarely used query that got slower does not alert. Its description and
  runbook point to `/api/v1/compare`, which names the cause.
- Completed buckets are read one row per query and bucket instead of one
  per query, so the comparison can place each bucket in time. The
  metrics are unchanged.

### Fixed
- `otelcol/` module: require `github.com/Naeem-Akhter/pgsm_exporter`
  v0.6.0 instead of the placeholder v0.0.0, so the receiver builds
  outside this repository. Use `otelcol/v0.6.1` or later.

## v0.6.0 (2026-12-04)

### Added
- PostgreSQL 19 support, tested in CI with pg_stat_monitor 2.4.1;
  PostgreSQL 18 joins the compatibility matrix too.
- MCP server (`--web.mcp`, off by default): `/mcp` serves the tracked
  queries over the Model Context Protocol with read-only tools
  (`top_queries`, `plan_changes`, `get_query`, and `snapshot_report`
  below), so AI assistants can
  investigate slow queries and plan changes. Stateless Streamable HTTP,
  behind the same TLS and basic auth as `/metrics`; cross-site browser
  requests are refused.
- Advisors and snapshot report: `/api/v1/report` (JSON, or Markdown with
  `?format=markdown`) and the `snapshot_report` MCP tool. Rule-based
  findings with evidence and advice: sequential scans with a filter on
  hot queries (from the captured plan), cache misses, slow latency tails,
  frequent errors, unstable plans, a dominant query, missed buckets, and
  pg_stat_monitor settings (`pgsm_normalized_query`,
  `pgsm_enable_query_plan`).
- Demo workload: a filtered scan on an unindexed column (`search.sql`).
- Helm chart 0.3.0: `config.mcp`.
- OpenTelemetry Collector receiver `pgstatmonitor` (alpha), in the
  nested module `otelcol/`: the exporter's bucket logic inside a
  Collector, emitting `postgresql.query.*` metrics with latency
  histograms. `otelcol/builder-config.yaml` builds a `pgsm-otelcol`
  distribution with the Collector builder.
- Juju Kubernetes charm `pgsm-exporter-k8s` (in `charm/`): COS
  integration over `metrics-endpoint` (scrape job and alert rules) and
  `grafana-dashboard`, DSN from a Juju secret or the `database`
  relation (`pg_read_all_stats` only), and the exporter's options as
  charm config. Alerts and dashboard are generated from the mixin.

## v0.5.0 (2026-12-03)

### Added
- `pg_stat_statements` module (`--collector.pg_stat_statements`):
  `pg_stat_statements_query_*_total` with the same suffixes, labels and
  `queryid` as the pg_stat_monitor metrics, totals that survive resets
  and evictions, and `pg_stat_statements_dealloc`. The mixin's
  `querySource` setting points the dashboard and recording rules at it.
- `custom` module (`--collector.custom`, `--collector.custom.config`):
  metrics from your own SQL in a YAML file, each query read-only with its
  own timeout, extension and version requirements and a series cap;
  example in `docs/custom-queries.example.yml`. The exporter refuses to
  start with an invalid file.
- `health` module (`--collector.health`): about twenty curated server
  metrics (connections, transactions, cache, temp files, deadlocks, size,
  transaction ID age, checkpoints on PostgreSQL 14 to 18, replication
  lag, autovacuum, dead tuples) and the `PgTransactionIDWraparoundRisk`
  and `PgConnectionsNearMax` alerts. The custom example's metrics now use
  a `custom_` prefix.
- OTLP push (`--otlp.endpoint`, `--otlp.interval`): the same metrics,
  pushed over OTLP/HTTP through the OpenTelemetry Prometheus bridge, with
  histograms as OTLP histograms; `OTEL_EXPORTER_OTLP_*` variables apply.
  Example Collector config in `docker/otel/collector.yml`.
- Helm chart 0.2.0: `modules.pgStatStatements`, `modules.health`, `customQueries` and `otlp`
  (stored in a ConfigMap; the pod restarts when it changes).

### Changed
- Docs: when plan capture fills pg_stat_monitor's shared memory it stops
  recording new entries, which is its expected behavior; the remedies
  (normalized queries, a larger `pgsm_max`) are documented with
  measurements, including that `pgsm_normalized_query` normalizes query
  text but not plan text, at the top level and inside functions.
- Demo: `pgsm_normalized_query = on`, so query text in the query API
  shows `$1` instead of literal values.

## v0.4.0 (2026-12-03)

### Added
- Optional modules: `--collector.<module>` flags, per-scrape detection of
  whether a module can run, and `pgsm_exporter_module_*` metrics.
- `activity` module: sessions by state and wait event, per query, and lock
  blocking by the blocking query (`pg_stat_activity_*`, `pg_locks_blocked_*`),
  with the `PgLocksBlockedTooLong` alert.
- `wait_sampling` module: time per wait event and per query from
  pg_wait_sampling (`pg_wait_sampling_seconds_total`,
  `pg_wait_sampling_query_seconds_total`), and a dashboard panel of
  average active sessions by wait event type. The demo image builds
  pg_wait_sampling 1.1.11.
- Helm chart (`deploy/helm/pgsm-exporter`) with ServiceMonitor and
  PrometheusRule, installed on kind in CI; Kubernetes guide for
  CloudNativePG and the Percona Operator.
- Monitoring mixin (`mixin/`) as the source of the alerts, new recording
  rules (`docs/rules.yml`: per-query p50/p95/p99, load, errors, average
  active sessions) and the dashboard, which now has a data source
  variable; CI checks generated files are current. Guide for running
  next to PMM.

- Compatibility matrix in CI: integration tests on PostgreSQL 14 to 18
  with pg_stat_monitor 2.4.1, and on 17 with 2.3.2 and 2.2.0.
- Overhead benchmark (`bench/overhead.sh`) and a Go benchmark of the
  exporter's own scrape cost, with results in the docs.

### Changed
- The query API reads the command type from any retained row that has
  it, since some pg_stat_monitor rows leave it empty.
- Alert annotations now point to the query API, and
  `PgStatMonitorPlanChangeSlower`'s summary says "rose 2x" (the factor is
  configurable).

## v0.3.0 (2026-12-02)

### Added
- Plan-change detection: `pg_stat_monitor_query_plan_changes_total`,
  `pg_stat_monitor_query_plans`, `pg_stat_monitor_query_plan_capture_enabled`
  and the `PgStatMonitorPlanChangeSlower` alert.
- Workload attribution by application name and sqlcommenter keys:
  `--pgsm.group-by`, `--pgsm.group-by-limit` and the
  `pg_stat_monitor_workload_*` metrics.
- Query API: `/api/v1/queries` and `/api/v1/queries/{queryid}`
  (`--web.query-api`), with "Show SQL" links in the dashboard.
- Documentation site with one runbook per alert; every alert has a
  `runbook_url`.
- CONTRIBUTING, SECURITY, code of conduct, issue and PR templates,
  Dependabot, govulncheck in CI.

### Changed
- The top-N cuts rank by recent load (`--pgsm.rank-half-life`, default
  15m) with hysteresis, instead of total time since tracking started.
  `--pgsm.rank-half-life=0` restores the old ranking.

## v0.2.0 (2026-12-02)

### Added
- Multi-arch container image on GHCR, signed with cosign, with an SBOM.
- TLS and basic auth through `--web.config.file`, landing page, `/-/healthy`.
- Missed-bucket detection: `pgsm_exporter_missed_buckets_total`,
  `pg_stat_monitor_bucket_duration_seconds`, `pg_stat_monitor_max_buckets`.
- Per-query latency histograms from `resp_calls`
  (`pg_stat_monitor_query_latency_seconds`, `--pgsm.histogram-top-n`).
- Errors by SQLSTATE: `pg_stat_monitor_query_errors_total`,
  `pg_stat_monitor_errors_total`, `--pgsm.errors-top-n`.
- Grafana panels for latency, errors and missed buckets; alert rules in
  `docs/alerts.yml` with promtool tests.

## v0.1.0 (2026-12-02)

### Added
- First release: per-query counters from pg_stat_monitor buckets with
  top-N cardinality control, idle eviction, deb/rpm packages, snap,
  Docker demo stack.
