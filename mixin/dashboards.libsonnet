// The dashboard is designed in Grafana and kept as JSON
// (dashboards/pgsm.json). This adds a datasource variable so it works
// with any Prometheus, and applies the configured uid and title.
{
  local c = $._config,
  local raw = std.parseJson(importstr 'dashboards/pgsm.json'),
  local ds = { type: 'prometheus', uid: '${datasource}' },
  // With pg_stat_statements as the query source, the counters' panels
  // read pg_stat_statements_query_*; histogram, error and plan panels
  // stay empty, as that data only exists in pg_stat_monitor.
  local source(expr) =
    if c.querySource == 'pg_stat_monitor' then expr
    else std.strReplace(expr, 'pg_stat_monitor_query_', c.querySource + '_query_'),
  local fixTargets(p) =
    if std.objectHas(p, 'targets') then { targets: [t + (if std.objectHas(t, 'expr') then { expr: source(t.expr) } else {}) for t in p.targets] } else {},
  local fixPanel(p) = p + fixTargets(p) + (if std.objectHas(p, 'datasource') then { datasource: ds } else {})
                      // A collapsed row holds its panels.
                      + (if std.objectHas(p, 'panels') then { panels: [fixPanel(q) for q in p.panels] } else {}),

  grafanaDashboards+:: {
    'pgsm.json': raw {
      uid: c.dashboardUID,
      title: c.dashboardTitle,
      panels: [fixPanel(p) for p in raw.panels],
      templating: {
        list: [{
          name: 'datasource',
          label: 'Prometheus',
          type: 'datasource',
          query: 'prometheus',
          current: {},
        }] + [v for v in raw.templating.list if v.name != 'datasource'],
      },
    },
  },
}
