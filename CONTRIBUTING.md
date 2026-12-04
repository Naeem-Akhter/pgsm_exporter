# Contributing to pgsm_exporter

Thanks for helping. Bug reports, docs fixes, dashboards, alert rules and
code are all welcome.

## Before you start

- For anything bigger than a small fix, open an issue first so we can
  agree on the approach.
- Keep the project's scope in mind: query-level data from
  pg_stat_monitor. Server-health metrics belong in
  [postgres_exporter](https://github.com/prometheus-community/postgres_exporter);
  see [the comparison](https://naeem-akhter.github.io/pgsm_exporter/comparison/).

## Development setup

You need Go (version in `go.mod`) and Docker.

```bash
go build -o bin/pgsm_exporter ./cmd/pgsm_exporter
docker compose up -d postgres            # PostgreSQL 18 + pg_stat_monitor on localhost:5432
PGSM_EXPORTER_DSN='postgres://pgsm_exporter:pgsm_exporter@localhost:5432/postgres' ./bin/pgsm_exporter
docker compose up -d --build             # full demo with Prometheus and Grafana
```

## Tests

```bash
go test -race ./...                      # unit tests, no database
go test -p 1 -race -tags integration ./...  # real SQL against the extension, needs Docker
go vet ./... && go vet -tags integration ./...
golangci-lint run                        # v2, same version as CI
make -C mixin                            # regenerate rules and dashboard
promtool test rules docs/alerts_test.yml # alert and recording rules
mkdocs build --strict                    # docs site (pip install mkdocs-material)
```

## Rules the code keeps

- A completed pg_stat_monitor bucket is counted exactly once; a failed
  read changes nothing, so the next scrape retries it.
- Database access goes through the `Source` interface, so the collector is
  unit-tested with a fake; new SQL also gets an integration test against
  the real extension, read as the least-privilege role.
- Labels stay bounded: never SQL text, client IPs or other unbounded values.
- Metric names: `pg_stat_monitor_*` for database data, `pgsm_exporter_*`
  for the exporter, counters end in `_total`, times in seconds.
- New metrics start at alpha in `metrics.lock` (`go test ./internal/stability -update`);
  stable and beta metrics change only through the [deprecation process](docs/stability.md).
- Tests are table-driven and compare exact exposition text with
  `testutil.CollectAndCompare`.

## Pull requests

- One feature or fix per PR, with tests.
- Alerts, recording rules and the dashboard are generated: edit
  `mixin/` (or export the dashboard over `mixin/dashboards/pgsm.json`),
  run `make -C mixin` and commit the result. CI checks it is up to date.
- Update `README.md` and the docs site (`docs/`) for any new metric or flag,
  and `CHANGELOG.md` under "Unreleased".
- Commit messages: a short imperative subject ("Add ..."), then why.
- CI must pass: lint, vet, unit, integration, govulncheck, Docker smoke
  test, packaging, snap and docs.

By contributing you agree that your work is licensed under the
[Apache License 2.0](LICENSE).
