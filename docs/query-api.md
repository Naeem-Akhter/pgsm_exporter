# Query API

Labels carry only the `queryid`. The exporter serves the SQL behind it as
JSON, next to `/metrics`, behind the same TLS and basic auth.

## Endpoints

`GET /api/v1/queries?limit=50`
:   The tracked queries, ranked like the metrics, with calls, execution
    seconds and plan changes.

`GET /api/v1/queries/{queryid}`
:   Text, command, relations, newest captured plan, databases, users,
    applications and last-seen time of one query.

`GET /api/v1/queries/{queryid}/index`
:   An index that would help the query, by the planner's estimate, with
    the [index advisor](index-advisor.md) on.

`GET /api/v1/report`
:   The [snapshot report](advisors.md) with advisor findings, as JSON
    or, with `?format=markdown`, Markdown.

With [several servers](configuration.md#several-servers-from-one-exporter)
every request also needs `?target=<name>`; without it the answer is 400,
and for an unknown name 404, both listing the names.

```bash
curl -s localhost:9188/api/v1/queries/-5191732810777595558
```

```json
{"queryid":"-5191732810777595558",
 "query":"SELECT pg_sleep(0.2) /*route='%2Fcheckout',controller='orders'*/",
 "command":"SELECT","relations":[],"plan":"Result",
 "databases":["postgres"],"users":["postgres"],"applications":["pgbench"],
 "last_seen":"2026-12-02T09:52:00Z","cached":false}
```

| Status | Meaning |
|---|---|
| 200 | Found. `"cached": true` means pg_stat_monitor has dropped the query (or PostgreSQL is down) and the answer comes from an earlier lookup; the last 1000 are kept. |
| 400 | `queryid` is not a 64-bit integer, or `limit` is out of range. |
| 404 | Not retained by pg_stat_monitor and never looked up before. |
| 503 | PostgreSQL could not be read and the query is not cached. |

`queryid` is a JSON string: queryids are signed 64-bit integers, and
JavaScript numbers are exact only up to 2^53.

## Grafana links

The bundled dashboard adds a "Show SQL" link to every per-query panel:
click a series to open `${exporter_url}/api/v1/queries/<queryid>`. Set the
dashboard variable `exporter_url` to where your browser reaches the
exporter.

## Security

Query text can contain literal values from the application unless
`pg_stat_monitor.pgsm_normalized_query` is on (recommended). Plans can
contain them either way: that setting does not normalize plan text. Protect the exporter
with `--web.config.file`, or turn the API off with `--web.query-api=false`.
Responses carry `Cache-Control: no-store`.
