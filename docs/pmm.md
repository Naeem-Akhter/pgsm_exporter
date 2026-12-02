# Running next to PMM

[Percona Monitoring and Management](https://www.percona.com/software/pmm)
already reads pg_stat_monitor for its Query Analytics (QAN). pgsm_exporter
does not replace QAN; it adds what QAN does not alert on: per-query
latency percentiles, plan changes, errors by SQLSTATE, blocking and wait
events, as Prometheus series with alert rules.

Both can read the same pg_stat_monitor at once: pg_stat_monitor's reads
do not consume buckets.

## Add the exporter to PMM

PMM 3 scrapes any Prometheus exporter registered as an external service.
On a host where `pmm-agent` runs and the exporter listens on 9188:

```bash
pmm-admin add external \
  --service-name=pgsm-exporter-db1 \
  --listen-port=9188 \
  --metrics-path=/metrics \
  --group=pgsm
```

If the exporter runs somewhere without `pmm-agent` (for example in
Kubernetes), use the serverless variant with its URL:

```bash
pmm-admin add external-serverless \
  --url=http://pgsm-exporter.monitoring:9188/metrics \
  --external-name=pgsm-exporter-db1 \
  --group=pgsm
```

Then import `docker/grafana/dashboards/pgsm.json` into PMM's Grafana and
pick PMM's Prometheus-compatible data source in its `datasource`
variable. Load `docs/alerts.yml` as PMM alert rules if you want the
alerts there too.

## Settings to share

PMM and pgsm_exporter read the same pg_stat_monitor settings. PMM's
documentation recommends values for `pgsm_bucket_time` and
`pgsm_max_buckets`; pgsm_exporter works with any of them, as long as it
scrapes more often than `pgsm_max_buckets × pgsm_bucket_time` (see
[Data loss window](how-it-works.md#data-loss-window)).

!!! note
    The commands follow PMM 3's `pmm-admin` documentation; this setup is
    not part of the project's CI. Check `pmm-admin add external --help`
    on your version.
