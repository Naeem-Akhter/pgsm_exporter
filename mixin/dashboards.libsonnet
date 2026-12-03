// The dashboard is designed in Grafana and kept as JSON
// (dashboards/pgsm.json). This adds a datasource variable so it works
// with any Prometheus, and applies the configured uid and title.
{
  local c = $._config,
  local raw = std.parseJson(importstr 'dashboards/pgsm.json'),
  local ds = { type: 'prometheus', uid: '${datasource}' },
  local fixPanel(p) = p + (if std.objectHas(p, 'datasource') then { datasource: ds } else {}),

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
