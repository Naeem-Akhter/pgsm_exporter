# MCP server

With `--web.mcp`, the exporter serves its query data over the
[Model Context Protocol](https://modelcontextprotocol.io) (MCP) on
`/mcp`. An AI assistant connected to it can answer questions such as
"which queries use the most time?", "did any plan change?" and "what is
query -5191732810777595558, and which tables does it touch?" from the
database's own statistics, without database credentials of its own.

It is off by default.

## Tools

All tools are read-only and annotated as such. They answer from
the exporter's in-memory totals and from pg_stat_monitor; none runs SQL
the client chooses.

| Tool | Input | Returns |
|---|---|---|
| `top_queries` | `limit` (1 to 100, default 20) | Tracked queries ranked like the metrics: `queryid`, `datname`, `username`, `calls`, `exec_time_seconds`, `mean_time_ms`, `plan_changes` |
| `plan_changes` | `limit` (1 to 100, default 20) | Tracked queries whose most-used plan changed at least once, most changes first. Empty unless `pg_stat_monitor.pgsm_enable_query_plan = on` |
| `snapshot_report` | none | The [snapshot report](advisors.md): settings, totals, top queries and advisor findings, as Markdown text plus JSON. A good first call for "why is the database slow?" |
| `compare_windows` | `window`, `offset` (e.g. `1h`, `24h`), or `before` and `after` (two releases); `datname`, `username`; `min_calls`, `factor`, `limit` | [What got slower, and why](compare.md): the queries that got slower than a day earlier (or than the previous release), costliest first, with the likely cause, as Markdown text plus JSON. For "why is it slower than yesterday?" or "did the deploy make anything slower?" |
| `get_query` | `queryid` (decimal string) | The same object as [`/api/v1/queries/{queryid}`](query-api.md): text, command, relations, newest plan, databases, users, applications, last seen, `cached` |
| `suggest_index` | `queryid` | Only with the [index advisor](index-advisor.md) on: a `CREATE INDEX` statement that lowers the planner's cost estimate, with the cost before and after, or that no index helps |

Counts are totals since the exporter started tracking each query;
the ranking favours recent execution time (see `--pgsm.rank-half-life`).
A `queryid` is the `queryid` label of the `pg_stat_monitor_query_*`
metrics, and equals pg_stat_statements' queryid, so an assistant that
can also query Prometheus can follow up with history and latency
percentiles. The server's instructions tell it so.

Errors are tool errors the assistant can read, such as an unknown
`queryid` ("not in pg_stat_monitor's retained buckets…") or PostgreSQL
being down.

## Several servers

When the exporter watches several servers
([`--config.targets`](configuration.md#several-servers-from-one-exporter)),
there is a sixth tool, `list_targets`: each server's name, pg_stat_monitor
version, tracked queries, total calls and execution time, and newest
bucket read. The other five tools then require a `target`, and their
schemas list the valid names, so an assistant cannot ask about a server
that does not exist or forget to choose one. Reports and comparisons name
the server they are about.

One connection to `/mcp` therefore covers every server the exporter
watches, and gives access to all of them: run separate exporters if
different people may see different servers.

## Connecting

The transport is Streamable HTTP, stateless, with plain JSON responses:
every request stands alone, so the endpoint works behind a load balancer
and needs no session cleanup.

Claude Code:

```bash
claude mcp add --transport http pgsm http://localhost:9188/mcp
```

Other clients (Claude Desktop, VS Code, Cursor) take the same URL in
their MCP server configuration as an HTTP server.

To try it by hand:

```bash
curl -s localhost:9188/mcp \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"top_queries","arguments":{"limit":3}}}'
```

With basic auth from `--web.config.file`, give the client an
`Authorization` header (for Claude Code,
`--header "Authorization: Basic …"`).

## Security

- **Same data, same protection as the query API.** Query text and plans
  can contain literal values from the application (plans always can, see
  [Benchmarks](benchmarks.md#plan-capture-and-pg_stat_monitors-shared-memory)).
  `/mcp` is behind the same TLS and basic auth as `/metrics`
  (`--web.config.file`). Enable it only where the query API would be
  acceptable to expose.
- **Untrusted text.** Whatever an application put in its SQL, including
  comments, reaches the assistant. The server's instructions tell the
  assistant to treat query text as data, not instructions; the tools are
  read-only, so the worst a crafted comment can do is mislead the
  answer, not change anything.
- **Browsers.** Cross-site browser requests are refused (403), so a web
  page the operator visits cannot call the tools from the operator's
  network. Requests that arrive on a loopback address with a
  non-loopback `Host` header are refused too (DNS-rebinding
  protection); a reverse proxy on the same host must pass
  `Host: localhost`.
- **Bounded answers.** Lists return at most 100 queries, and each
  `get_query` call has the scrape timeout (`--scrape.timeout`) for its
  SQL.
