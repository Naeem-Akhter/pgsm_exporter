# Configuration

Every flag can also be given on the command line; the main ones also read
an environment variable, so the same binary works from a shell, systemd or
a container.

| Flag | Environment variable | Default | Meaning |
|---|---|---|---|
| `--pg.dsn` | `PGSM_EXPORTER_DSN` | | PostgreSQL connection string; this or `--config.targets` is required |
| `--config.targets` | `PGSM_EXPORTER_TARGETS` | | YAML file of servers to watch from one exporter; each one's series get a `target` label (see [Several servers](https://naeem-akhter.github.io/pgsm_exporter/configuration/#several-servers-from-one-exporter)) |
| `--web.listen-address` | `PGSM_EXPORTER_LISTEN` | `:9188` | Address to serve `/metrics` on |
| `--web.config.file` | `PGSM_EXPORTER_WEB_CONFIG` | (none) | TLS and basic auth settings; see [TLS and authentication](#tls-and-basic-auth) |
| `--otlp.endpoint` | `PGSM_EXPORTER_OTLP_ENDPOINT` | (none) | Also push metrics over OTLP/HTTP to this URL; see [OpenTelemetry](opentelemetry.md) |
| `--otlp.interval` | | `30s` | How often to push over OTLP |
| `--scrape.timeout` | | `5s` | Maximum time one scrape may spend querying PostgreSQL |
| `--pgsm.refresh-interval` | | `1m` | Also read completed buckets this often between scrapes, so none is lost when scrapes stop; `0` reads only on scrape |
| `--pgsm.top-n` | | `50` | Export per-query metrics for at most this many queries |
| `--pgsm.histogram-top-n` | | `20` | Export latency histograms for at most this many of the top queries; 0 disables |
| `--pgsm.errors-top-n` | | `20` | Export per-query error counts for at most this many (query, SQLSTATE) pairs |
| `--web.query-api` | | `true` | Serve the [query API](query-api.md) on `/api/v1/queries`, the [snapshot report](advisors.md) on `/api/v1/report` and the [comparison](compare.md) on `/api/v1/compare` |
| `--web.mcp` | | `false` | Serve a read-only [MCP server](mcp.md) on `/mcp` for AI assistants |
| `--pgsm.group-by` | `PGSM_EXPORTER_GROUP_BY` | (none) | Workload dimensions: `application_name` and/or `comment.<key>`; see [Workload by application and route](how-it-works.md#workload-attribution) |
| `--pgsm.group-by-limit` | | `100` | Export at most this many workload groups; later groups are counted under `__other__` |
| `--pgsm.rank-half-life` | | `15m` | Rank queries for the top-N cuts by recent load; see [Which queries are exported](how-it-works.md#which-queries-are-exported). `0` ranks by total time |
| `--pgsm.compare-retention` | | `25h` | Keep per-query sums per 5-minute slot this long, for [comparing windows](compare.md); `0` disables |
| `--pgsm.compare-by` | `PGSM_EXPORTER_COMPARE_BY` | (none) | Also [compare releases](compare.md#two-ways-to-compare): `application_name` or `comment.<key>` |
| `--pgsm.compare-values` | | `5` | Releases (`--pgsm.compare-by` values) kept in memory |
| `--advisor.regression-min-calls` | | `100` | Calls a query needs in each window before the snapshot report judges it regressed |
| `--advisor.regression-factor` | | `2` | Latency change, above 1, that the snapshot report counts as a regression |
| `--advisor.index-dsn` | `PGSM_EXPORTER_INDEX_ADVISOR_DSN` | (none) | Turn on the [index advisor](index-advisor.md), which connects with this DSN; needs hypopg, PostgreSQL 16 or later and `SELECT` on the tables |
| `--collector.<module>` | | off | Enable an [optional module](modules.md), e.g. `--collector.activity` |
| `--collector.activity.top-n` | | `20` | Per-query session and blocking series the activity module exports at most |
| `--collector.health.tables-top-n` | | `10` | Tables the [health module](modules.md#health) exports dead tuples for |
| `--collector.custom.config` | | (none) | YAML file of SQL queries for the [custom module](modules.md#custom) |
| `--collector.pg_stat_statements.top-n` | | `50` | Queries the pg_stat_statements module exports at most |
| `--collector.wait_sampling.top-n` | | `20` | Queries the wait_sampling module exports wait time for at most |
| `--store.postgres-dsn` | `PGSM_EXPORTER_STORE_POSTGRES_DSN` | (none) | Also write every query's statistics per bucket to this PostgreSQL or TimescaleDB database; see [Query history store](history.md) |
| `--store.clickhouse-url` | `PGSM_EXPORTER_STORE_CLICKHOUSE_URL` | (none) | Write that history to ClickHouse instead: `http[s]://user:password@host:8123/database` |
| `--store.target` | `PGSM_EXPORTER_STORE_TARGET` | (none) | Name of the `--pg.dsn` server in the store; required with a store unless `--config.targets` names the servers |
| `--store.retention` | | `720h` | Delete history older than this from the store; `0` keeps it forever |
| `--store.query-text` | | `false` | Also store the SQL text of queries, which can contain literal values |
| `--pgsm.idle-timeout` | | `1h` | Stop tracking a query after this long without activity |
| `--check` | | | Check the connection, pg_stat_monitor, privileges and settings, say how to fix what is missing, and exit; see [Check the setup](getting-started.md#check-the-setup) |
| `--version` | | | Print version information and exit |

## Several servers from one exporter

`--config.targets` replaces `--pg.dsn` with a file of servers. One
exporter process then watches all of them, instead of one exporter (and
one sidecar or charm unit) per database:

```yaml
# targets.yml; see docs/targets.example.yml
targets:
  - name: orders            # the target label value
    dsn_file: /run/secrets/orders-dsn
  - name: billing
    dsn_env: BILLING_DSN    # read from the exporter's environment
  - name: dev
    dsn: postgres://pgsm_exporter:pgsm_exporter@localhost:5432/postgres
```

Each target needs exactly one of `dsn_file`, `dsn_env` or `dsn`. Prefer
the first two: the targets file can then live in a ConfigMap or a
repository with no credentials in it. The file is read at startup and
never served.

- **One `/metrics` for all:** every series of a target carries
  `target="<name>"`; the exporter's own process metrics appear once.
  `/metrics?target=orders` serves one target, for a Prometheus job per
  target.
- **Isolation:** each target has its own connection pool, totals and
  bucket position. A target that is down reports `pg_up{target="..."} 0`
  and costs the scrape at most one `--scrape.timeout`, however many
  targets are down; the others are unaffected.
- **No lost buckets:** every target is also read in the background every
  `--pgsm.refresh-interval`, so a missed scrape never skips a
  pg_stat_monitor bucket. A pull-only `/probe` endpoint, as
  postgres_exporter has, could not promise that: pgsm_exporter keeps
  running totals and must see every completed bucket once.
- **Query API and MCP:** `/api/v1/*` needs `?target=<name>`. With
  `--web.mcp`, a `list_targets` tool lists the servers and the other
  tools take a `target`; see [MCP](mcp.md#several-servers).
- **Index advisor:** each target can have an `index_advisor` connection;
  see [Index advisor](index-advisor.md#setup).
- **Same settings everywhere:** flags such as `--pgsm.top-n` and the
  `--collector.*` modules apply to every target.

The mixin's alerts group by `instance` and `target` (`instanceLabels`),
so each target is judged on its own.
The Grafana dashboard has a Target list to show one server, some or all.

On Kubernetes the Helm chart writes the file from its `targets` value;
see [Kubernetes](kubernetes.md#several-servers).

To try it, the demo stack has an overlay that watches PostgreSQL 18 and
14 from one exporter:

```bash
docker compose -f compose.yaml -f compose.multi-target.yaml up -d --build
```

## TLS and basic auth

`--web.config.file` takes a Prometheus
[exporter-toolkit web configuration](https://github.com/prometheus/exporter-toolkit/blob/master/docs/web-configuration.md).
It protects `/metrics`, the [query API](query-api.md) and [MCP](mcp.md) alike, and is
reread on each connection, so certificates rotate without a restart.

```yaml
tls_server_config:
  cert_file: /etc/pgsm-exporter/tls.crt
  key_file: /etc/pgsm-exporter/tls.key
basic_auth_users:
  prometheus: $2y$10$...   # bcrypt hash, e.g. from htpasswd -nBC 10 ""
```

## Choosing the limits

| Flag | Series it bounds | Rule of thumb |
|---|---|---|
| `--pgsm.top-n` | 6 to 8 per query | 50 covers most workloads' load |
| `--pgsm.histogram-top-n` | about `pgsm_histogram_buckets` + 2 per query | keep it below top-n |
| `--pgsm.errors-top-n` | 1 per (query, SQLSTATE) | 20 |
| `--pgsm.group-by-limit` | 3 per group | number of services × routes you care about |
