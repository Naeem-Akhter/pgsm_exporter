# Kubernetes

## Helm chart

The chart is in
[`deploy/helm/pgsm-exporter`](https://github.com/Naeem-Akhter/pgsm_exporter/tree/main/deploy/helm/pgsm-exporter).
CI lints it, validates every template against the Kubernetes and
Prometheus Operator schemas, and installs it on a kind cluster against a
real pg_stat_monitor before each merge.

```bash
git clone https://github.com/Naeem-Akhter/pgsm_exporter
kubectl create secret generic pgsm-dsn \
  --from-literal=dsn='postgres://pgsm_exporter:<password>@my-db:5432/postgres'
helm install pgsm pgsm_exporter/deploy/helm/pgsm-exporter \
  --set database.existingSecret=pgsm-dsn \
  --set serviceMonitor.enabled=true \
  --set prometheusRule.enabled=true
```

| Value | Default | Meaning |
|---|---|---|
| `database.existingSecret` / `database.dsnKey` | `""` / `dsn` | Secret and key holding the DSN (recommended) |
| `database.dsn` | `""` | DSN in plain values; the chart creates a Secret. Avoid in Git. |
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

**One exporter per PostgreSQL instance.** pg_stat_monitor keeps its
statistics in each server's shared memory, so a primary and its replicas
each have their own. Point the DSN at one instance; to watch a replica's
read queries too, install a second release with that replica's address.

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
helm install pgsm pgsm_exporter/deploy/helm/pgsm-exporter \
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
