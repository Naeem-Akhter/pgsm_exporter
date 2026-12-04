# Getting started

## Try the demo

Requires Docker with Compose.

```bash
git clone https://github.com/Naeem-Akhter/pgsm_exporter
cd pgsm_exporter
docker compose up -d --build
```

This starts PostgreSQL 18 with pg_stat_monitor, the exporter, a light
pgbench workload tagged with sqlcommenter comments, Prometheus and Grafana.
After a couple of minutes open <http://localhost:3000> (no login). The
workload includes a slow query (`SELECT pg_sleep(0.2)`, route
`/checkout`) and a statement that fails with SQLSTATE `22012` every few
seconds.

## Prepare the database

pg_stat_monitor must be loaded at server start and created in the database
the exporter connects to:

```ini
# postgresql.conf
shared_preload_libraries = 'pg_stat_monitor'
# optional, for plan-change and per-route metrics:
pg_stat_monitor.pgsm_enable_query_plan = on
pg_stat_monitor.pgsm_extract_comments = on
```

```sql
CREATE EXTENSION pg_stat_monitor;

-- Least privilege: pg_read_all_stats lets the exporter see every user's queries.
CREATE ROLE pgsm_exporter LOGIN PASSWORD 'secret';
GRANT pg_read_all_stats TO pgsm_exporter;
```

## Supported versions

| PostgreSQL | pg_stat_monitor | Status |
|---|---|---|
| 14, 15, 16, 17, 18, 19 | 2.4.1 | Tested in CI (PostgreSQL 19 needs pg_stat_monitor 2.4.1 or later) |
| 17 | 2.3.2, 2.2.0 | Tested in CI |
| any | 2.1.x and older | Not supported: the integration tests fail on 2.1.1 (rows without a command type) |

Optional modules: `activity` needs PostgreSQL 14 or later (`query_id`,
`pg_locks.waitstart`); `wait_sampling` was tested with pg_wait_sampling
1.1.11.

## Run the exporter

=== "Container"

    ```bash
    docker run -p 9188:9188 \
      -e PGSM_EXPORTER_DSN='postgres://pgsm_exporter:secret@db:5432/postgres' \
      ghcr.io/naeem-akhter/pgsm_exporter:latest
    ```

=== "deb / rpm"

    Download the package from the
    [releases page](https://github.com/Naeem-Akhter/pgsm_exporter/releases),
    install it, set the DSN in `/etc/default/pgsm-exporter`, then
    `systemctl enable --now pgsm-exporter`.

=== "Binary"

    ```bash
    PGSM_EXPORTER_DSN='postgres://pgsm_exporter:secret@db:5432/postgres' ./pgsm_exporter
    ```

Release images and checksums are signed with cosign; see
[Verifying releases](https://github.com/Naeem-Akhter/pgsm_exporter#verifying-releases).

## Scrape it

```yaml
# prometheus.yml
scrape_configs:
  - job_name: pgsm
    scrape_interval: 30s   # less than pgsm_bucket_time (60 s by default)
    static_configs:
      - targets: ['db-host:9188']
rule_files: [alerts.yml]   # from docs/alerts.yml, see Alerts and runbooks
```

Then import `docker/grafana/dashboards/pgsm.json` into Grafana.
