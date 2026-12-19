# pgsm_exporter

[![CI](https://github.com/Naeem-Akhter/pgsm_exporter/actions/workflows/ci.yml/badge.svg)](https://github.com/Naeem-Akhter/pgsm_exporter/actions/workflows/ci.yml)
[![Docs](https://img.shields.io/badge/docs-naeem--akhter.github.io-blue)](https://naeem-akhter.github.io/pgsm_exporter/)

Documentation: <https://naeem-akhter.github.io/pgsm_exporter/> (setup,
metrics, how it works, and a runbook for every alert).

A Prometheus exporter for [pg_stat_monitor](https://github.com/percona/pg_stat_monitor),
Percona's query-performance extension for PostgreSQL. Written in Go.

General-purpose PostgreSQL exporters already exist (for example
[postgres_exporter](https://github.com/prometheus-community/postgres_exporter)).
This one does one thing: turn pg_stat_monitor's per-query statistics into
correct Prometheus counters, with label cardinality under control.

![Grafana dashboard](docs/dashboard.png)

## Quick start (demo)

Requires Docker with Compose.

```bash
docker compose up -d --build
```

This starts PostgreSQL 18 with pg_stat_monitor, the exporter, a light pgbench
workload, Prometheus and Grafana. After a couple of minutes, open:

- Grafana dashboard: <http://localhost:3000> (no login needed)
- Prometheus: <http://localhost:9090>
- Raw metrics: <http://localhost:9188/metrics>

The workload includes a deliberately slow query (`SELECT pg_sleep(0.2)`),
which should top the "slowest queries" panel at about 200 ms per call and
the p99 panel at about 210 ms (the top of its histogram range), and a
statement that fails with division by zero (SQLSTATE `22012`) every few
seconds. Prometheus loads the alerting rules from
[`docs/alerts.yml`](docs/alerts.yml); see them at
<http://localhost:9090/alerts>.

Stop everything with `docker compose down`. If you ran the demo before
v0.4, start with `docker compose down -v` once, so the database is
recreated with the extensions the newer demo uses.

## Installing from packages

On Debian and Ubuntu (amd64 and arm64), from the signed APT repository,
which has the last five releases:

```bash
sudo install -d -m 0755 /etc/apt/keyrings
sudo curl -fsSL -o /etc/apt/keyrings/pgsm-exporter.asc https://naeem-akhter.github.io/pgsm_exporter/apt/pgsm-exporter.asc
sudo curl -fsSL -o /etc/apt/sources.list.d/pgsm-exporter.sources https://naeem-akhter.github.io/pgsm_exporter/apt/pgsm-exporter.sources
sudo apt update && sudo apt install pgsm-exporter
```

Each [release](https://github.com/Naeem-Akhter/pgsm_exporter/releases) also has
`.deb` and `.rpm` packages for amd64 and arm64, plus plain tarballs. The
packages install the binary as `/usr/bin/pgsm_exporter`, a hardened systemd
unit `pgsm-exporter.service`, a `pgsm-exporter` system user, and the
configuration file `/etc/default/pgsm-exporter`.

```bash
sudo apt install ./pgsm-exporter_<version>_amd64.deb   # Debian, Ubuntu
sudo dnf install ./pgsm-exporter_<version>_amd64.rpm   # Fedora, RHEL
```

The service is not started on install, because it needs a connection
string first. Set `PGSM_EXPORTER_DSN` in `/etc/default/pgsm-exporter`
(see [Database setup](#database-setup)), then:

```bash
sudo systemctl enable --now pgsm-exporter
```

The `.rpm` packages are not signed yet, so recent Fedora releases need
`--nosignature` (or `dnf install --nogpgcheck`).

### Verifying releases

Release files and images are signed with [cosign](https://docs.sigstore.dev/)
keyless signing: the signature is tied to this repository's release
workflow, not to a key. Each tarball also has an SPDX SBOM
(`*.tar.gz.sbom.json`), and the image carries an SBOM attestation.

```bash
# The image
cosign verify ghcr.io/naeem-akhter/pgsm_exporter:<version> \
  --certificate-identity-regexp '^https://github.com/Naeem-Akhter/pgsm_exporter/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# Downloaded files: verify the checksum list, then the files against it
cosign verify-blob checksums.txt --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/Naeem-Akhter/pgsm_exporter/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --ignore-missing -c checksums.txt
```

### Snap

Install from the [Snap Store](https://snapcraft.io/pgsm-exporter), for
amd64 and arm64:

```bash
sudo snap install pgsm-exporter             # latest release (stable)
sudo snap install pgsm-exporter --edge      # latest commit on main
```

To build it yourself instead (on Ubuntu, `snapcraft` builds in an LXD
container):

```bash
sudo snap install snapcraft --classic
snapcraft pack
sudo snap install --dangerous ./pgsm-exporter_*.snap
```

The snap runs under strict confinement with only the `network` and
`network-bind` interfaces. Its service starts once a connection string is
set, and restarts whenever an option changes:

```bash
sudo snap set pgsm-exporter dsn='postgres://pgsm_exporter:secret@db:5432/postgres'
sudo snap set pgsm-exporter listen-address=:9188 args='--pgsm.top-n=100'
sudo snap logs pgsm-exporter
```

`sudo snap unset pgsm-exporter dsn` stops and disables it again. Snap
options are readable only by root.

## Kubernetes

A Helm chart ([source](deploy/helm/pgsm-exporter)) is published to GHCR,
with a ServiceMonitor and the alert rules as a PrometheusRule. See the
[Kubernetes guide](https://naeem-akhter.github.io/pgsm_exporter/kubernetes/)
for CloudNativePG and the Percona Operator.

```bash
kubectl create secret generic pgsm-dsn --from-literal=dsn='postgres://pgsm_exporter:<password>@my-db:5432/postgres'
helm install pgsm oci://ghcr.io/naeem-akhter/charts/pgsm-exporter --set database.existingSecret=pgsm-dsn --set serviceMonitor.enabled=true
```

On Juju, the [`pgsm-exporter-k8s` charm](charm) integrates with the
Canonical Observability Stack: Prometheus scrapes it and loads the alert
rules, Grafana gets the dashboard. The DSN comes from a Juju secret or
the `database` relation with a PostgreSQL charm.

## OpenTelemetry

The exporter can push its metrics over OTLP (`--otlp.endpoint`). If you
run an OpenTelemetry Collector anyway, the `pgstatmonitor` receiver in
[`otelcol/`](otelcol) reads pg_stat_monitor from inside the Collector
with the same bucket logic, emitting `postgresql.query.*` metrics.
`otelcol/builder-config.yaml` builds a Collector with it. See
[OpenTelemetry](https://naeem-akhter.github.io/pgsm_exporter/opentelemetry/).

## Running the exporter

```bash
go build -o bin/pgsm_exporter ./cmd/pgsm_exporter
PGSM_EXPORTER_DSN='postgres://pgsm_exporter:secret@db:5432/postgres' ./bin/pgsm_exporter
```

or with the container image (amd64 and arm64, from v0.2.0):

```bash
docker run -p 9188:9188 -e PGSM_EXPORTER_DSN='postgres://...' ghcr.io/naeem-akhter/pgsm_exporter:latest
```

To build the image from source instead: `docker build -t pgsm_exporter .`

| Flag | Environment variable | Default | Meaning |
|---|---|---|---|
| `--pg.dsn` | `PGSM_EXPORTER_DSN` | | PostgreSQL connection string; this or `--config.targets` is required |
| `--config.targets` | `PGSM_EXPORTER_TARGETS` | | YAML file of servers to watch from one exporter; each one's series get a `target` label (see [Several servers](https://naeem-akhter.github.io/pgsm_exporter/configuration/#several-servers-from-one-exporter)) |
| `--web.listen-address` | `PGSM_EXPORTER_LISTEN` | `:9188` | Address to serve `/metrics` on |
| `--web.config.file` | `PGSM_EXPORTER_WEB_CONFIG` | (none) | TLS and basic auth settings; see [TLS and authentication](#tls-and-authentication) |
| `--otlp.endpoint` | `PGSM_EXPORTER_OTLP_ENDPOINT` | (none) | Also push metrics over OTLP/HTTP to this URL; see [OpenTelemetry](https://naeem-akhter.github.io/pgsm_exporter/opentelemetry/) |
| `--otlp.interval` | | `30s` | How often to push over OTLP |
| `--scrape.timeout` | | `5s` | Maximum time one scrape may spend querying PostgreSQL |
| `--pgsm.refresh-interval` | | `1m` | Also read completed buckets this often between scrapes, so none is lost when scrapes stop; `0` reads only on scrape |
| `--pgsm.top-n` | | `50` | Export per-query metrics for at most this many queries |
| `--pgsm.histogram-top-n` | | `20` | Export latency histograms for at most this many of the top queries; 0 disables |
| `--pgsm.errors-top-n` | | `20` | Export per-query error counts for at most this many (query, SQLSTATE) pairs |
| `--web.query-api` | | `true` | Serve the [query API](#query-api) on `/api/v1/queries`, the [snapshot report](#advisors-and-snapshot-report) on `/api/v1/report` and the [comparison](#what-got-slower-and-why) on `/api/v1/compare` |
| `--web.mcp` | | `false` | Serve a read-only [MCP server](#mcp-server-for-ai-assistants) on `/mcp` |
| `--pgsm.group-by` | `PGSM_EXPORTER_GROUP_BY` | (none) | Workload dimensions: `application_name` and/or `comment.<key>`; see [Workload by application and route](#workload-by-application-and-route) |
| `--pgsm.group-by-limit` | | `100` | Export at most this many workload groups; later groups are counted under `__other__` |
| `--pgsm.rank-half-life` | | `15m` | Rank queries for the top-N cuts by recent load; see [Which queries are exported](#which-queries-are-exported). `0` ranks by total time |
| `--pgsm.compare-retention` | | `25h` | Keep per-query sums per 5-minute slot this long, for [comparing windows](https://naeem-akhter.github.io/pgsm_exporter/compare/); `0` disables |
| `--pgsm.compare-by` | `PGSM_EXPORTER_COMPARE_BY` | (none) | Also [compare releases](https://naeem-akhter.github.io/pgsm_exporter/compare/#two-ways-to-compare): `application_name` or `comment.<key>` |
| `--pgsm.compare-values` | | `5` | Releases (`--pgsm.compare-by` values) kept in memory |
| `--advisor.regression-min-calls` | | `100` | Calls a query needs in each window before the snapshot report judges it regressed |
| `--advisor.regression-factor` | | `2` | Latency change, above 1, that the snapshot report counts as a regression |
| `--advisor.index-dsn` | `PGSM_EXPORTER_INDEX_ADVISOR_DSN` | (none) | Turn on the [index advisor](https://naeem-akhter.github.io/pgsm_exporter/index-advisor/), which connects with this DSN; needs hypopg, PostgreSQL 16 or later and `SELECT` on the tables |
| `--collector.<module>` | | off | Enable an [optional module](#optional-modules), e.g. `--collector.activity` |
| `--collector.activity.top-n` | | `20` | Per-query session and blocking series the activity module exports at most |
| `--collector.health.tables-top-n` | | `10` | Tables the health module exports dead tuples for, most first |
| `--collector.custom.config` | | (none) | YAML file of SQL queries for the custom module; see [docs/custom-queries.example.yml](docs/custom-queries.example.yml) |
| `--collector.pg_stat_statements.top-n` | | `50` | Queries the pg_stat_statements module exports at most |
| `--collector.wait_sampling.top-n` | | `20` | Queries the wait_sampling module exports wait time for at most |
| `--store.postgres-dsn` | `PGSM_EXPORTER_STORE_POSTGRES_DSN` | (none) | Also write every query's statistics per bucket to this PostgreSQL or TimescaleDB database; see [Query history store](https://naeem-akhter.github.io/pgsm_exporter/history/) |
| `--store.clickhouse-url` | `PGSM_EXPORTER_STORE_CLICKHOUSE_URL` | (none) | Write that history to ClickHouse instead: `http[s]://user:password@host:8123/database` |
| `--store.target` | `PGSM_EXPORTER_STORE_TARGET` | (none) | Name of the `--pg.dsn` server in the store; required with a store unless `--config.targets` names the servers |
| `--store.retention` | | `720h` | Delete history older than this from the store; `0` keeps it forever |
| `--store.query-text` | | `false` | Also store the SQL text of queries, which can contain literal values |
| `--pgsm.idle-timeout` | | `1h` | Stop tracking a query after this long without activity |
| `--check` | | | Check the connection, pg_stat_monitor, privileges and settings, say how to fix what is missing, and exit; see [Check the setup](https://naeem-akhter.github.io/pgsm_exporter/getting-started/#check-the-setup) |
| `--version` | | | Print version information and exit |

Besides `/metrics`, the exporter serves a landing page on `/` and
`/-/healthy`, which answers `OK` while the process runs (use it for
liveness probes; `pg_up` reports the database).

### TLS and authentication

`/metrics` is plain HTTP without authentication by default. To add TLS,
basic auth or both, pass a web configuration file in the standard
[Prometheus exporter-toolkit format](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md):

```yaml
# /etc/pgsm-exporter/web.yml
tls_server_config:
  cert_file: /etc/pgsm-exporter/tls.crt
  key_file: /etc/pgsm-exporter/tls.key
basic_auth_users:
  # bcrypt hash, e.g. from: htpasswd -nBC 12 "" | tr -d ':\n'
  prometheus: $2y$12$...
```

```bash
pgsm_exporter --web.config.file=/etc/pgsm-exporter/web.yml
```

The file is checked at startup and reread on each new connection, so
certificates can be renewed without a restart. Authentication covers
every path, including `/-/healthy`. The matching Prometheus job:

```yaml
- job_name: pgsm
  scheme: https
  tls_config:
    ca_file: /etc/prometheus/pgsm-ca.crt
  basic_auth:
    username: prometheus
    password_file: /etc/prometheus/pgsm-password
  static_configs:
    - targets: ["db1:9188"]
```

With the packages, set `PGSM_EXPORTER_WEB_CONFIG` in
`/etc/default/pgsm-exporter`; the files must be readable by the
`pgsm-exporter` user. With the snap, put the files in
`/var/snap/pgsm-exporter/common/` and pass
`args='--web.config.file=/var/snap/pgsm-exporter/common/web.yml'`.

### Database setup

pg_stat_monitor must be loaded at server start and created in the database
the DSN points to:

```
# postgresql.conf
shared_preload_libraries = 'pg_stat_monitor'
```

```sql
CREATE EXTENSION pg_stat_monitor;

-- A least-privilege login for the exporter. pg_read_all_stats lets it
-- see statistics for all users' queries.
CREATE ROLE pgsm_exporter LOGIN PASSWORD 'secret';
GRANT pg_read_all_stats TO pgsm_exporter;
```

If the extension is missing, the exporter keeps running and reports
`pg_stat_monitor_installed 0`.

### Compatibility

The integration tests run against each of these combinations in CI:

| PostgreSQL | pg_stat_monitor | Status |
|---|---|---|
| 14, 15, 16, 17, 18, 19 | 2.4.1 | Tested in CI (PostgreSQL 19 needs pg_stat_monitor 2.4.1 or later) |
| 17 | 2.3.2, 2.2.0 | Tested in CI |
| any | 2.1.x and older | Not supported: the integration tests fail on 2.1.1 (rows without a command type) |

Optional modules: `activity` needs PostgreSQL 14 or later (`query_id`,
`pg_locks.waitstart`); `wait_sampling` was tested with pg_wait_sampling
1.1.11.

## Metrics

The Stability column says how much a metric may change between releases; see the [stability policy](https://naeem-akhter.github.io/pgsm_exporter/stability/).

| Metric | Type | Stability | Labels | Meaning |
|---|---|---|---|---|
| `pg_up` | gauge | stable | | 1 if the last scrape reached PostgreSQL |
| `pg_stat_monitor_installed` | gauge | stable | | 1 if the extension exists in the connected database |
| `pg_stat_monitor_info` | gauge | stable | `version` | Extension version; value is always 1 |
| `pg_stat_monitor_bucket_duration_seconds` | gauge | stable | | Length of one bucket (`pgsm_bucket_time`) |
| `pg_stat_monitor_max_buckets` | gauge | stable | | Buckets kept (`pgsm_max_buckets`) |
| `pg_stat_monitor_query_calls_total` | counter | stable | `datname`, `username`, `queryid` | Executions |
| `pg_stat_monitor_query_exec_time_seconds_total` | counter | stable | `datname`, `username`, `queryid` | Execution time |
| `pg_stat_monitor_query_rows_total` | counter | stable | `datname`, `username`, `queryid` | Rows returned or affected |
| `pg_stat_monitor_query_shared_blks_hit_total` | counter | stable | `datname`, `username`, `queryid` | Shared buffer hits |
| `pg_stat_monitor_query_shared_blks_read_total` | counter | stable | `datname`, `username`, `queryid` | Shared blocks read from disk or OS cache |
| `pg_stat_monitor_query_latency_seconds` | histogram | stable | `datname`, `username`, `queryid` | Execution time per call, from pg_stat_monitor's histogram (top `--pgsm.histogram-top-n` queries) |
| `pg_stat_monitor_query_errors_total` | counter | stable | `datname`, `username`, `queryid`, `sqlcode` | Executions that failed with ERROR or worse (top `--pgsm.errors-top-n`) |
| `pg_stat_monitor_errors_total` | counter | stable | `sqlcode` | Failed executions of all queries, by SQLSTATE |
| `pg_stat_monitor_query_plan_changes_total` | counter | beta | `datname`, `username`, `queryid` | Times the query's most-used plan changed from one bucket to the next (see [Plan changes](#plan-changes)) |
| `pg_stat_monitor_query_plans` | gauge | beta | `datname`, `username`, `queryid` | Distinct plans seen for the query, ignoring constants |
| `pg_stat_monitor_query_plan_capture_enabled` | gauge | beta | | 1 if `pgsm_enable_query_plan` is on; the plan metrics need it |
| `pg_stat_monitor_workload_calls_total` | counter | beta | `datname` + `--pgsm.group-by` fields | Executions of all queries, by application name and/or sqlcommenter keys |
| `pg_stat_monitor_workload_exec_time_seconds_total` | counter | beta | same | Execution time of all queries, by group |
| `pg_stat_monitor_workload_rows_total` | counter | beta | same | Rows returned or affected, by group |
| `pg_stat_monitor_workload_latency_seconds` | histogram | alpha | same | Execution time per call of all queries in the group, from pg_stat_monitor's histogram; the SLI for [latency SLOs](https://naeem-akhter.github.io/pgsm_exporter/slo/) |
| `pg_stat_monitor_tracked_workload_groups` | gauge | beta | | Workload groups with their own series (at most `--pgsm.group-by-limit`) |
| `pg_stat_monitor_comments_capture_enabled` | gauge | beta | | 1 if `pgsm_extract_comments` is on; `comment.<key>` grouping needs it |
| `pg_stat_monitor_tracked_query_errors` | gauge | stable | | (query, SQLSTATE) pairs held in memory, before the top-N cut |
| `pg_stat_monitor_tracked_queries` | gauge | stable | | Queries held in memory, before the top-N cut |
| `pg_stat_monitor_last_bucket_timestamp_seconds` | gauge | stable | | Start time of the newest bucket counted |
| `pgsm_exporter_last_scrape_duration_seconds` | gauge | stable | | Duration of the last scrape |
| `pgsm_exporter_scrape_errors_total` | counter | stable | `stage` | Scrape errors by stage: `ping`, `version`, `settings`, `buckets` |
| `pgsm_exporter_missed_buckets_total` | counter | stable | | Buckets overwritten before the exporter read them (see [Data loss](#data-loss)) |
| `pgsm_exporter_module_enabled` | gauge | beta | `module` | 1 if the module is switched on with `--collector.<module>` |
| `pgsm_exporter_module_available` | gauge | beta | `module` | 1 if an enabled module can run against the database (extension present, settings right); the log says why not |
| `pgsm_exporter_module_scrape_duration_seconds` | gauge | beta | `module` | Duration of the module's last scrape |
| `pgsm_exporter_module_scrape_errors_total` | counter | beta | `module` | Failed module scrapes |
| `pgsm_exporter_store_rows_written_total` | counter | alpha | | Rows added to the [history store](https://naeem-akhter.github.io/pgsm_exporter/history/); the `pgsm_exporter_store_*` metrics exist only with a store configured |
| `pgsm_exporter_store_rows_dropped_total` | counter | alpha | | Rows lost because the store was down or slow for too long, or refused them |
| `pgsm_exporter_store_errors_total` | counter | alpha | `operation` | Failed store operations: `init`, `write`, `query_text`, `restore`, `expire` |
| `pgsm_exporter_store_queued_rows` | gauge | alpha | | Rows waiting to be written |
| `pgsm_exporter_store_last_write_timestamp_seconds` | gauge | alpha | | When the store last accepted a batch |
| `pgsm_exporter_build_info` | gauge | stable | `version`, `revision`, `branch`, `goversion`, `goos`, `goarch`, `tags` | Build information; value is always 1 |

Per-query counters start when the exporter first sees a query. Useful queries:

```promql
# Top 10 queries by load (execution seconds per second)
topk(10, rate(pg_stat_monitor_query_exec_time_seconds_total[5m]))

# Mean time per call
rate(pg_stat_monitor_query_exec_time_seconds_total[5m])
  / rate(pg_stat_monitor_query_calls_total[5m])

# 99th percentile time per call, per query
histogram_quantile(0.99,
  sum by (datname, username, queryid, le) (rate(pg_stat_monitor_query_latency_seconds_bucket[5m])))
```

Failed statements, which pg_stat_statements does not record at all:

```promql
# Errors per second by SQLSTATE (22012 division by zero, 40P01 deadlock,
# 57014 statement timeout, 23505 unique violation, ...)
sum by (sqlcode) (rate(pg_stat_monitor_errors_total[5m]))

# The queries failing most
topk(10, rate(pg_stat_monitor_query_errors_total[5m]))
```

pg_stat_monitor stores a failed statement on a row of its own, so its
`queryid` can differ from the `queryid` of the same statement when it
succeeds; look it up the same way as any other `queryid`.

pg_stat_statements only records the mean and standard deviation of a
query's time; pg_stat_monitor also counts calls per latency range
(`resp_calls`), which is what makes percentiles possible. The ranges come
from the `pg_stat_monitor.pgsm_histogram_min`, `_max` and `_buckets`
settings (by default 22 ranges from 1 ms to 100 s, logarithmic) and are
read from the extension on each scrape, so the `le` labels always match
the server. A percentile is only as precise as the range it falls in;
narrow `pgsm_histogram_min`/`_max` around your real latencies for sharper
numbers.

Use rate windows of several minutes: the counters only move once per
pg_stat_monitor bucket (60 s by default).

### Workload by application and route

"Which service is hurting the database?" pg_stat_monitor records each
statement's `application_name` and, with
`pg_stat_monitor.pgsm_extract_comments = on`, its SQL comments. ORMs and
frameworks that use [sqlcommenter](https://google.github.io/sqlcommenter/)
append tags such as `/*route='%2Forders',controller='orders'*/` to every
statement. `--pgsm.group-by` turns those into labels on the
`pg_stat_monitor_workload_*` counters:

```bash
pgsm_exporter --pgsm.group-by=application_name,comment.route
```

```promql
# Database time per route
sum by (route) (rate(pg_stat_monitor_workload_exec_time_seconds_total[5m]))

# p95 statement latency per route, from the server-side histogram
histogram_quantile(0.95, sum by (route, le) (rate(pg_stat_monitor_workload_latency_seconds_bucket[5m])))
```

The workload latency histogram is what [latency SLOs](https://naeem-akhter.github.io/pgsm_exporter/slo/)
are built on: "99% of `/checkout` statements within 250 ms", with
multi-window burn-rate alerts generated by the mixin.

The workload metrics have no `queryid`, so their cardinality is the number
of distinct groups, capped by `--pgsm.group-by-limit`. A group keeps its
series until it is idle for `--pgsm.idle-timeout`; once the limit is
reached, new groups are counted under the label value `__other__` (so the
counters never move between series). Choose keys with few values:
`route`, `controller`, `service`, `action`. `traceparent` and
`tracestate` are rejected, since they change with every request. A
missing key gives an empty label value.

### Plan changes

A query that suddenly gets slower often got a new plan: statistics changed
after `ANALYZE`, a parameter value hit a skewed column, or an index was
dropped. With `pg_stat_monitor.pgsm_enable_query_plan = on`, pg_stat_monitor
records the plan each execution used, and the exporter counts how often a
query's most-used plan changes from one bucket to the next.

pg_stat_monitor's own `planid` cannot be used for this: it hashes the plan
text including constants, so `Index Cond: (id = 42)` and `(id = 43)` get
different `planid`s for the same plan. The exporter fingerprints the plan
text with numbers and quoted strings removed instead.

```promql
# Queries whose plan changed in the last hour
increase(pg_stat_monitor_query_plan_changes_total[1h]) > 0

# ... and whose p99 latency rose at the same time (see docs/alerts.yml)
```

Plan capture stores each plan's text in pg_stat_monitor's shared memory,
one entry per distinct text, and the text includes constants. When that
memory is full, pg_stat_monitor stops recording new entries until its
buckets rotate and logs "Hash table is out of memory"; that is its
expected behavior, so size for it. With literal values on a busy server
it can happen within seconds. The remedies: normalize the queries
(parameterized or prepared statements, whose generic plans show `$1`;
`pgsm_normalized_query = on` normalizes query text but not plan text),
or give pg_stat_monitor more shared memory with
`pg_stat_monitor.pgsm_max`. See
[Benchmarks](https://naeem-akhter.github.io/pgsm_exporter/benchmarks/)
for the measurements. The `PgStatMonitorPlanChangeSlower` alert in
[docs/alerts.yml](docs/alerts.yml) fires when a plan change comes with a
latency regression.

To see the SQL behind a `queryid`, use the [query API](#query-api), or:

```sql
SELECT query FROM pg_stat_monitor WHERE queryid = <queryid> LIMIT 1;
```

### Query API

Labels carry only the `queryid`, never SQL text. The exporter serves the
text next to the metrics instead, as JSON:

```bash
curl -s localhost:9188/api/v1/queries?limit=5        # tracked queries, most load first
curl -s localhost:9188/api/v1/queries/-5191732810777595558
```

```json
{"queryid":"-5191732810777595558",
 "query":"SELECT pg_sleep(0.2) /*route='%2Fcheckout',controller='orders'*/",
 "command":"SELECT","relations":[],"plan":"Result",
 "databases":["postgres"],"users":["postgres"],"applications":["pgbench"],
 "last_seen":"2026-12-02T09:52:00Z","cached":false}
```

`queryid` is a JSON string because queryids are 64-bit and JavaScript
numbers are exact only up to 2^53. pg_stat_monitor keeps a query only
for `pgsm_max_buckets` × `pgsm_bucket_time`; the exporter remembers the
last 1000 lookups, so a query looked up before still answers
(`"cached": true`) after pg_stat_monitor drops it or while PostgreSQL is
down. Unknown queryids return 404.

The demo dashboard links every per-query panel to this API ("Show SQL"
when you click a series). Set the dashboard's `exporter_url` variable to
where your browser reaches the exporter.

Query text and plans can contain literal values from the application
(unless `pg_stat_monitor.pgsm_normalized_query` is on), so the API is
protected by the same TLS and basic auth as `/metrics`
(`--web.config.file`). Turn it off with `--web.query-api=false`.

### What got slower, and why

`/api/v1/compare` compares every tracked query between the last hour and
the same hour a day earlier (or any window and offset), ranks the ones
that got slower by the extra database time it cost, and names the likely
cause: a plan change (with both plans and when it switched), more rows
per call, more reads from disk, or more calls. With
`--pgsm.compare-by=application_name` or `comment.release` it compares two
releases instead.

```bash
curl -s localhost:9188/api/v1/compare
curl -s 'localhost:9188/api/v1/compare?before=v41&after=v42'
```

Details, thresholds and memory use: [What got slower, and why](https://naeem-akhter.github.io/pgsm_exporter/compare/).

### Query history store

Off by default. `--store.postgres-dsn` also writes every query of every
bucket, not only the top N, to a PostgreSQL or TimescaleDB database, or
`--store.clickhouse-url` to ClickHouse, where Grafana can read it. A store that is down never delays a scrape, and after
a restart the comparison history is reloaded from it:

```bash
PGSM_EXPORTER_STORE_POSTGRES_DSN='postgres://pgsm_history:secret@history-db:5432/pgsm_history' \
pgsm_exporter --store.target=orders
```

Setup, tables and example queries: [Query history store](https://naeem-akhter.github.io/pgsm_exporter/history/).

### Advisors and snapshot report

`/api/v1/report` sums up the workload and runs rule-based advisors over
it: sequential scans with a filter on hot queries (from the captured
plan), cache misses, slow latency tails, frequent errors, unstable
plans, a single dominant query, and pg_stat_monitor settings that limit
what can be seen. Each finding carries the evidence and what to check.

```bash
curl -s 'localhost:9188/api/v1/report?format=markdown'   # or JSON without ?format
```

Thresholds and details: [Advisors and snapshot report](https://naeem-akhter.github.io/pgsm_exporter/advisors/).

### MCP server for AI assistants

With `--web.mcp`, the exporter also serves the same data over the
[Model Context Protocol](https://modelcontextprotocol.io) on `/mcp`, so
an assistant such as Claude, Copilot or Cursor can answer "what got slow
in the last hour, and why?" from your database's own statistics. The
tools are read-only:

| Tool | Answers |
|---|---|
| `top_queries` | Which queries use the most execution time (calls, total and mean time, plan changes) |
| `plan_changes` | Which queries changed execution plan, most changes first |
| `get_query` | SQL text, plan, relations, users and applications behind a `queryid` |
| `snapshot_report` | The [snapshot report](#advisors-and-snapshot-report) with advisor findings |
| `compare_windows` | [What got slower](#what-got-slower-and-why) than a day ago or than the previous release, and the likely cause |
| `suggest_index` | With the [index advisor](https://naeem-akhter.github.io/pgsm_exporter/index-advisor/) on: which index would help a query, by the planner's estimate (hypopg; nothing is created) |
| `list_targets` | With `--config.targets`: the servers watched, and where the execution time goes; the other tools then take a `target` |

```bash
claude mcp add --transport http pgsm http://localhost:9188/mcp
```

The tools never run SQL the client chooses, and the `queryid` they return
is the `queryid` label of the metrics, so the assistant can go on to query
Prometheus for history. Off by default; it is protected like the query
API. See [MCP server](https://naeem-akhter.github.io/pgsm_exporter/mcp/).

## Optional modules

The core reads pg_stat_monitor only. Optional modules read other
statistics, keyed by the same `queryid` where possible, so a dashboard can
go from "this query is slow" to "it is blocked by that one". Each module is
off until enabled with `--collector.<module>`, and checks on every scrape
whether it can run (an extension present, a setting on); if not,
`pgsm_exporter_module_available{module="..."}` is 0 and the log says why,
while the rest of the scrape carries on.

| Module | Reads | Metrics |
|---|---|---|
| `activity` | `pg_stat_activity`, `pg_locks`, `pg_blocking_pids()` | `pg_stat_activity_sessions{datname,state,wait_event_type}`; `pg_stat_activity_query_sessions{datname,queryid,state,wait_event_type}` (non-idle sessions per query, top `--collector.activity.top-n`); `pg_locks_blocked_sessions` and `pg_locks_blocked_max_wait_seconds` `{datname,blocking_queryid,blocking_state}` |
| `wait_sampling` | `pg_wait_sampling_profile` ([pg_wait_sampling](https://github.com/postgrespro/pg_wait_sampling), preloaded and created) | `pg_wait_sampling_seconds_total{event_type,event}`; `pg_wait_sampling_query_seconds_total{queryid,event_type}` (top `--collector.wait_sampling.top-n`); `pg_wait_sampling_profile_period_seconds` |
| `pg_stat_statements` | `pg_stat_statements` (preloaded and created) | `pg_stat_statements_query_{calls,exec_time_seconds,rows,shared_blks_hit,shared_blks_read}_total{datname,username,queryid}` (top `--collector.pg_stat_statements.top-n`); `pg_stat_statements_dealloc`; `pg_stat_statements_stats_reset_timestamp_seconds` |
| `custom` | your SQL, from a YAML file (`--collector.custom.config`) | metrics you name; `pgsm_exporter_custom_query_up`, `_errors_total`, `pgsm_exporter_custom_series_dropped_total` per query |
| `health` | `pg_stat_database`, `pg_stat_checkpointer` (or `pg_stat_bgwriter` before 17), `pg_stat_replication`, `pg_stat_user_tables`, `pg_database` | about twenty server metrics: connections, transactions, cache, temp files, deadlocks, database size, transaction ID age, checkpoints, replication lag, autovacuum workers, dead tuples |

**activity.** `queryid` here is PostgreSQL's `query_id`, which is the same
value as pg_stat_monitor's `queryid` (checked by an integration test), so
`/api/v1/queries/<blocking_queryid>` shows the blocking SQL. It needs
`compute_query_id` on or `auto` (pg_stat_monitor turns it on). A blocked
session is attributed to the sessions directly blocking it; the blocker's
query is the one it runs now or, when `idle in transaction`, the one it
ran last, which need not be the statement that took the lock.
`blocking_state="idle in transaction"` is the classic culprit: an
application that opened a transaction and went away. Sessions waiting for
a lock taken while parsing (for example on a table another session has
locked) do not have a query id yet, so they count in
`pg_stat_activity_sessions` but not per query.
`pg_blocking_pids()` briefly takes the lock manager's locks, so it is only
called for sessions already waiting on a lock.

**pg_stat_statements.** For servers without pg_stat_monitor (most
managed services offer only pg_stat_statements), or next to it. The
metrics mirror `pg_stat_monitor_query_*`: same suffixes, same labels, and
the same `queryid`, since both extensions use PostgreSQL's `query_id`
(an integration test checks this). Set `querySource:
'pg_stat_statements'` in the [mixin](mixin/) to point the dashboard and
recording rules at them. Latency histograms, errors, plan changes and
workload attribution need pg_stat_monitor. pg_stat_statements' counters
are cumulative but reset with `pg_stat_statements_reset()` and when an
entry is evicted; the exporter builds its own totals from each entry's
increase, so `rate()` stays correct. A rising
`pg_stat_statements_dealloc` means `pg_stat_statements.max` is too small.

**health.** A curated set of about twenty server metrics, so a small
setup can run one exporter: connections against `max_connections`,
commits and rollbacks, cache hits, temp bytes, deadlocks, database size,
transaction ID age (wraparound), checkpoints, replication lag on both
sides, autovacuum workers and the tables with most dead tuples. It is
not a replacement for postgres_exporter's catalog; it comes with the
`PgTransactionIDWraparoundRisk` and `PgConnectionsNearMax` alerts.

**custom.** Your own SQL as metrics, from a YAML file, for anything the
built-in collectors do not cover (a replication slot, a business table,
another extension's view). Each query runs in a read-only transaction
with its own `statement_timeout`, can require an extension or a minimum
server version, and has a `max_series` cap; label columns become labels,
numeric columns become gauges or counters with names you choose. A bad
file stops the exporter at startup instead of failing quietly. See
[docs/custom-queries.example.yml](docs/custom-queries.example.yml).

**wait_sampling.** pg_wait_sampling samples every process every
`profile_period` (10 ms) and counts samples per wait event and query.
Samples × period is time, so `rate(pg_wait_sampling_seconds_total[5m])`
is the average number of sessions in each wait event: an "average active
sessions" view, per query too. Running on CPU shows as
`event_type="CPU"`; idle waits (background processes' `Activity`, and
sessions waiting for their next statement) are left out. The exporter keeps its own totals from each row's increase, so
`pg_wait_sampling_reset_profile()` does not reset the counters.

```promql
# Average active sessions by wait event type
sum by (event_type) (rate(pg_wait_sampling_seconds_total[5m]))

# Where one query spends its time
sum by (event_type) (rate(pg_wait_sampling_query_seconds_total{queryid="<id>"}[5m]))
```

```promql
# Who is blocking whom, by the blocking query
sum by (blocking_queryid, blocking_state) (pg_locks_blocked_sessions)
```

## Design notes

**Buckets become counters.** pg_stat_monitor does not keep running totals as
pg_stat_statements does. It stores statistics per time bucket (60 s by
default) and keeps only the last few buckets (10 by default). Prometheus
counters must only go up, so the exporter builds its own totals: each scrape
asks for completed buckets newer than the last one counted, adds them, and
exports the sums. A completed bucket never changes, so each one is counted
exactly once.

Consequences:

- Counters reset when the exporter restarts, which Prometheus handles like
  any counter reset. On startup the exporter counts the buckets that
  pg_stat_monitor still retains.
- `pg_stat_monitor_reset()` and PostgreSQL restarts do not reset the
  counters, because the totals live in the exporter.
- If a scrape fails, the totals are exported unchanged and the missed
  buckets are counted on the next successful scrape, as long as
  pg_stat_monitor still retains them.
- Concurrent scrapes are serialized with a mutex so the same bucket cannot
  be counted twice.

<a id="data-loss"></a>**Data loss.** pg_stat_monitor overwrites its oldest bucket when it
starts a new one, so it holds `pgsm_max_buckets × pgsm_bucket_time` of
history (10 minutes by default). If the exporter cannot read for longer
than that (it is down, or PostgreSQL is unreachable from it), the
overwritten buckets are gone and the counters undercount. The exporter
detects this from the database clock and the bucket settings, logs a
warning, and adds the number of lost buckets to
`pgsm_exporter_missed_buckets_total`. A lost bucket may have been empty;
the counter says data could be missing, not how much. Alert on it:

```yaml
- alert: PgStatMonitorMissedBuckets
  expr: increase(pgsm_exporter_missed_buckets_total[30m]) > 0
  annotations:
    summary: pg_stat_monitor overwrote buckets before pgsm_exporter read them
```

This rule and others (latency regression, plan change, error rate,
deadlocks, lock waits, PostgreSQL unreachable) are in
[`docs/alerts.yml`](docs/alerts.yml), recording rules in
[`docs/rules.yml`](docs/rules.yml), both generated from the
[monitoring mixin](mixin/) and tested with `promtool`. Running PMM? See
[running next to PMM](https://naeem-akhter.github.io/pgsm_exporter/pmm/).

Raise `pgsm_max_buckets` (it costs shared memory) if the exporter may be
away longer than the window, for example during upgrades.

**Cardinality.** Each `(datname, username, queryid)` is one series per
metric. Only the top `--pgsm.top-n` queries are exported (see below). A latency histogram adds about 24 series per query (one per
range, plus `_sum` and `_count`), so it is exported only for the top
`--pgsm.histogram-top-n` of them. The SQL text is deliberately not a label. pg_stat_monitor also
splits rows by client IP, application name, plan and top-level flag; the
exporter sums those away.

**Memory.** Totals for a query are dropped after `--pgsm.idle-timeout`
without activity. Time is measured with the database's bucket timestamps,
so clock skew between the exporter and the database does not matter.
`pg_stat_monitor_tracked_queries` shows how many queries are held.

<a id="which-queries-are-exported"></a>**Which queries are exported.** The top-N cuts rank queries by *recent*
execution time: each query's time counts half as much after every
`--pgsm.rank-half-life` (15 minutes by default, measured on bucket
timestamps). A new expensive query reaches the dashboard within minutes
instead of waiting to overtake hours of history from a moderate one.
Queries already exported keep their place unless a challenger has 25%
more recent load, so series do not flap when two queries are close.
A query that leaves the top N keeps its totals in memory, so its counters
continue, without a reset, if it comes back. `--pgsm.rank-half-life=0`
ranks by total time since tracking started, as before v0.3.

## Development

```
cmd/pgsm_exporter/       main: flags, HTTP server, graceful shutdown
internal/collector/      prometheus.Collector, SQL, running totals
internal/api/            JSON query API (/api/v1/queries)
internal/module/         optional modules (--collector.<name>) and their framework
internal/testpg/         PostgreSQL test container for integration tests
docker/postgres/         PostgreSQL + pg_stat_monitor image (built from source)
mixin/                   monitoring mixin: source of docs/alerts.yml, docs/rules.yml and the dashboard
docker/grafana/          provisioned datasource and dashboard (generated)
docker/prometheus/       scrape config
docker/workload/         pgbench scripts for the demo
deploy/helm/             Helm chart (files/alerts.yml must match docs/alerts.yml; CI checks)
packaging/               systemd unit, config file and install scripts for .deb/.rpm
snap/                    snapcraft.yaml, configure hook and service wrapper
```

```bash
go test -race ./...                      # unit tests, no database needed
go test -race -tags integration ./...    # integration tests, needs Docker
docker compose up -d postgres            # just the database, on localhost:5432
docker compose -f compose.yaml -f compose.multi-target.yaml up -d --build  # demo with PostgreSQL 18 and 14
```

To build the release artifacts locally (into `dist/`):

```bash
goreleaser release --snapshot --clean
```

To release, push a version tag. The release workflow builds everything,
pushes the multi-arch image to GHCR, signs the image and `checksums.txt`
with cosign, creates a draft GitHub release to review and publish, and
publishes the Helm chart. The chart's `appVersion` must be the new version,
and its `version` new too (a published chart version is never replaced):

```bash
git tag v0.2.0 && git push origin v0.2.0
```

Unit tests use a fake data source. Integration tests use
[testcontainers-go](https://golang.testcontainers.org/) to start the
`docker/postgres` image and run the real SQL, including a check that every
call is counted exactly once across incremental reads.

See [CONTRIBUTING.md](CONTRIBUTING.md) for the pull request checklist
and [SECURITY.md](SECURITY.md) to report a vulnerability.

CI (GitHub Actions) runs golangci-lint, `go vet`, govulncheck, unit and integration tests,
builds the binary, builds and smoke-tests the Docker image, builds the
release packages and the multi-arch release image without publishing
them, smoke-tests that image. A separate Snap workflow builds the snap on amd64
and arm64, checks that its service starts under strict confinement, and
releases it to the Snap Store: `edge` from `main`, `stable` from version
tags.

## Roadmap

- Packaging: signed `.rpm` packages and a DNF repository.

## License

Copyright 2026 Naeem Akhter.
Licensed under the [Apache License, Version 2.0](LICENSE).
