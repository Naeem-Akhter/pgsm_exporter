# pgsm-exporter-k8s

A Juju Kubernetes charm for [pgsm_exporter](../README.md): query-level
PostgreSQL metrics from pg_stat_monitor, wired into the
[Canonical Observability Stack](https://charmhub.io/topics/canonical-observability-stack)
(COS).

```bash
charmcraft pack                                     # in this directory
juju deploy ./pgsm-exporter-k8s_amd64.charm \
  --resource exporter-image=ghcr.io/naeem-akhter/pgsm_exporter:0.8.0

# The database to monitor: a Juju secret with a DSN (least privilege:
# a role with pg_read_all_stats only) ...
juju add-secret pgsm-dsn dsn='postgres://pgsm_exporter:...@db:5432/postgres'
juju grant-secret pgsm-dsn pgsm-exporter-k8s
juju config pgsm-exporter-k8s dsn-secret=secret:...

# ... and COS: Prometheus scrapes it and loads the alert rules, Grafana
# gets the dashboard.
juju integrate pgsm-exporter-k8s:metrics-endpoint prometheus-k8s
juju integrate pgsm-exporter-k8s:grafana-dashboard grafana-k8s
```

Instead of `dsn-secret`, you can relate it to a PostgreSQL charm
(`juju integrate pgsm-exporter-k8s:database postgresql-k8s`); it asks for
a user with `pg_read_all_stats` in the `postgres` database.
pg_stat_monitor must be preloaded and created in that database.

| Option | Default | |
|---|---|---|
| `dsn-secret` | | Juju secret ID with a `dsn` key; wins over the relation |
| `top-n` | `50` | `--pgsm.top-n` |
| `group-by` | | `--pgsm.group-by`, e.g. `application_name,comment.route` |
| `compare-by` | | `--pgsm.compare-by`, e.g. `comment.release`: compare queries between releases (image 0.7.0+) |
| `collectors` | | Optional modules: `activity`, `wait_sampling`, `pg_stat_statements`, `health` |
| `query-api` | `true` | `--web.query-api` (query API and snapshot report) |
| `mcp` | `false` | `--web.mcp` |

The DSN reaches the workload in its environment, never on the command
line. The alert rules and dashboard are generated from `mixin/`
(`make -C mixin`), the same as for Helm and the demo.

## Development

```bash
charmcraft fetch-libs                                # lib/, pinned in charmcraft.yaml
uv run --group unit pytest tests/unit
uv run --group lint ruff check src tests && uv run --group lint ruff format --check src tests
charmcraft pack
CHARM_PATH=... PGSM_TEST_DSN=... uv run --group integration pytest tests/integration
```
