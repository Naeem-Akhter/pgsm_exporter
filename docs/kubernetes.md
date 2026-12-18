# Kubernetes

## Helm chart

The chart is in
[`deploy/helm/pgsm-exporter`](https://github.com/Naeem-Akhter/pgsm_exporter/tree/main/deploy/helm/pgsm-exporter).
CI lints it, validates every template against the Kubernetes and
Prometheus Operator schemas, and installs it on a kind cluster against a
real pg_stat_monitor before each merge.

```bash
kubectl create secret generic pgsm-dsn \
  --from-literal=dsn='postgres://pgsm_exporter:<password>@my-db:5432/postgres'
helm install pgsm oci://ghcr.io/naeem-akhter/charts/pgsm-exporter \
  --set database.existingSecret=pgsm-dsn \
  --set serviceMonitor.enabled=true \
  --set prometheusRule.enabled=true
```

Add `--version` to pin a chart version. `helm show values
oci://ghcr.io/naeem-akhter/charts/pgsm-exporter` prints every setting.
Charts are signed with cosign; to verify one:

```bash
cosign verify ghcr.io/naeem-akhter/charts/pgsm-exporter:<version> \
  --certificate-identity-regexp '^https://github.com/Naeem-Akhter/pgsm_exporter/\.github/workflows/chart\.yml@refs/(heads/main|tags/v)' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

| Value | Default | Meaning |
|---|---|---|
| `database.existingSecret` / `database.dsnKey` | `""` / `dsn` | Secret and key holding the DSN (recommended) |
| `database.dsn` | `""` | DSN in plain values; the chart creates a Secret. Avoid in Git. |
| `targets` | `[]` | [Several servers](#several-servers) from one exporter, instead of `database` (exporter 0.8.0 or later) |
| `config.*` | see `values.yaml` | `topN`, `histogramTopN`, `errorsTopN`, `rankHalfLife`, `groupBy`, `queryAPI`, `mcp`, `scrapeTimeout` |
| `modules.activity`, `modules.waitSampling`, `modules.pgStatStatements`, `modules.health` | `false` | [Optional modules](modules.md) |
| `customQueries` | `{}` | [Custom SQL](modules.md#custom) in the module's YAML format; stored in a ConfigMap and enables `--collector.custom` |
| `otlp.endpoint`, `otlp.interval` | `""`, `30s` | Also push over [OTLP](opentelemetry.md) |
| `extraEnv` | `[]` | Extra environment variables, e.g. `OTEL_EXPORTER_OTLP_HEADERS` from a Secret |
| `webConfigSecret` | `""` | Secret with `web.yml` for TLS and basic auth; probes switch to HTTPS |
| `serviceMonitor.enabled`, `prometheusRule.enabled` | `false` | Prometheus Operator resources; the rule is the project's [alert rules](runbooks/index.md) |

The pod runs as non-root with a read-only root filesystem, no
capabilities and no service-account token. Liveness checks the process
only (`/-/healthy`): a database outage shows as `pg_up 0` and does not
restart the exporter.

### Several servers

pg_stat_monitor keeps its statistics in each server's shared memory, so
a primary and its replicas each have their own, and each needs to be
read. List them under `targets` and one exporter watches them all:

```yaml
# values.yaml
targets:
  - {name: orders, existingSecret: orders-dsn}                # key "dsn"
  - {name: billing, existingSecret: billing-dsn, dsnKey: uri}
```

The chart mounts each Secret as a file and writes a targets file that
holds only names and paths. Every series of a server gets a
`target="<name>"` label; see
[Several servers from one exporter](configuration.md#several-servers-from-one-exporter).
For the [index advisor](index-advisor.md), add
`indexAdvisor: {existingSecret: orders-index-advisor, dsnKey: dsn}` to a
target. With a single `database`, set `PGSM_EXPORTER_INDEX_ADVISOR_DSN`
from a Secret through `extraEnv`.
The exporter reads the DSNs at startup, so restart it after changing a
Secret. Keep `replicaCount: 1`: a second replica would export every
server twice.

## CloudNativePG

The CloudNativePG operand images do not include pg_stat_monitor, so the
cluster needs an image that does. Build one from the operand image,
compiling pg_stat_monitor as this project's
[`docker/postgres/Dockerfile`](https://github.com/Naeem-Akhter/pgsm_exporter/blob/main/docker/postgres/Dockerfile)
does, or install Percona's package. With PostgreSQL 18 and CloudNativePG
1.29 or later you can instead ship it as an
[image volume extension](https://cloudnative-pg.io/docs/1.30/imagevolume_extensions).

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: app-db
spec:
  instances: 3
  imageName: registry.example.com/postgresql-pgsm:18   # your image
  postgresql:
    shared_preload_libraries: [pg_stat_monitor]
    parameters:
      pg_stat_monitor.pgsm_enable_query_plan: "on"     # optional
      pg_stat_monitor.pgsm_extract_comments: "on"      # optional
  bootstrap:
    initdb:
      postInitSQL:
        - CREATE EXTENSION IF NOT EXISTS pg_stat_monitor
  managed:
    roles:
      - name: pgsm_exporter
        login: true
        inRoles: [pg_read_all_stats]
        passwordSecret: {name: pgsm-exporter-password}   # basic-auth Secret: username, password
```

Then create the DSN Secret for the primary's service, `app-db-rw`, and
install the chart as above:

```bash
kubectl create secret generic pgsm-dsn \
  --from-literal=dsn='postgres://pgsm_exporter:<password>@app-db-rw:5432/postgres?sslmode=require'
```

`postInitSQL` runs in the `postgres` database, which is where the
exporter connects in this example; create the extension in whichever
database the DSN names.

### The primary and its replicas

`app-db-rw` follows the primary, so after a failover it leads to another
server with its own statistics, and the replicas' read queries are never
seen. To watch every instance, give each one a Service that selects it by
the operator's `cnpg.io/instanceName` label, and make each a target:

```yaml
# One per instance: app-db-1, app-db-2, app-db-3.
apiVersion: v1
kind: Service
metadata:
  name: app-db-1-direct
spec:
  selector:
    cnpg.io/cluster: app-db
    cnpg.io/instanceName: app-db-1
  ports:
    - {name: postgres, port: 5432}
```

```bash
for i in 1 2 3; do
  kubectl create secret generic "pgsm-app-db-$i" \
    --from-literal=dsn="postgres://pgsm_exporter:<password>@app-db-$i-direct:5432/postgres?sslmode=require"
done
```

```yaml
# values.yaml
targets:
  - {name: app-db-1, existingSecret: pgsm-app-db-1}
  - {name: app-db-2, existingSecret: pgsm-app-db-2}
  - {name: app-db-3, existingSecret: pgsm-app-db-3}
```

The role and the extension replicate from the primary, so nothing needs
creating on a replica. CloudNativePG gives a replacement instance a new
number (`app-db-4`), so after one is replaced, update the list: the old
name reports `pg_up{target="app-db-1"} 0`, which fires `PgsmExporterPostgresDown`.

## Percona Operator for PostgreSQL

Percona's PostgreSQL images ship pg_stat_monitor, and the operator can
enable it for you:

```yaml
apiVersion: pgv2.percona.com/v2
kind: PerconaPGCluster
metadata:
  name: app-db
spec:
  extensions:
    builtin:
      pg_stat_monitor: true
  users:
    - name: pgsm_exporter
      databases: [postgres]
```

The operator creates a Secret `app-db-pguser-pgsm_exporter` with a
connection URI under the key `uri`. Grant the role the statistics
privilege once (`GRANT pg_read_all_stats TO pgsm_exporter;`), then:

```bash
helm install pgsm oci://ghcr.io/naeem-akhter/charts/pgsm-exporter \
  --set database.existingSecret=app-db-pguser-pgsm_exporter \
  --set database.dsnKey=uri
```

PMM, which the operator can also deploy, reads pg_stat_monitor for its
Query Analytics; pgsm_exporter can run next to it and adds latency
histograms, plan-change and lock metrics to your own Prometheus.

!!! note
    The CloudNativePG and Percona manifests follow those operators'
    documented fields, but CI does not run them against the operators.
    Check field names against the operator version you run.

## Juju and the Canonical Observability Stack

The [`pgsm-exporter-k8s`](https://github.com/Naeem-Akhter/pgsm_exporter/tree/main/charm)
charm runs the exporter on a Juju Kubernetes model and integrates it
with [COS](https://charmhub.io/topics/canonical-observability-stack):

```bash
juju deploy ./pgsm-exporter-k8s_amd64.charm \
  --resource exporter-image=ghcr.io/naeem-akhter/pgsm_exporter:0.8.0
juju add-secret pgsm-dsn dsn='postgres://pgsm_exporter:...@db:5432/postgres'
juju grant-secret pgsm-dsn pgsm-exporter-k8s
juju config pgsm-exporter-k8s dsn-secret=secret:... collectors=health
juju integrate pgsm-exporter-k8s:metrics-endpoint prometheus-k8s
juju integrate pgsm-exporter-k8s:grafana-dashboard grafana-k8s
```

Over `metrics-endpoint` Prometheus gets the scrape job and the
[alert rules](runbooks/index.md), with Juju topology labels added; over
`grafana-dashboard` Grafana gets the bundled dashboard. Instead of a
secret, the `database` relation with a PostgreSQL charm provides a user
with `pg_read_all_stats` in the `postgres` database (pg_stat_monitor
must be preloaded and created there). The unit is blocked, with the
reason in `juju status`, until it has a database, and on invalid config.

Charm options mirror the exporter's flags: `top-n`, `group-by`,
`collectors` (optional modules), `query-api`, `mcp`. See the charm's
[README](https://github.com/Naeem-Akhter/pgsm_exporter/blob/main/charm/README.md).
