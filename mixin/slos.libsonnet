// Latency SLOs: "99% of /checkout statements finish within 250 ms over
// 28 days". Each SLO in _config.slos becomes recording rules, multi-window
// multi-burn-rate alerts (Google SRE workbook, chapter 5), and a Sloth and
// a Pyrra spec for teams that already run one of those. See docs/slo.md.
//
// The SLI comes from pg_stat_monitor's server-side latency histogram, so
// the "good" events are statements at or under a histogram range edge.
// The threshold must be one of those edges: anything else would need
// interpolation inside a range, which silently overstates or understates
// the good ratio. The build fails with the nearest edges instead.
{
  local c = $._config,
  local h = c.pgsmHistogram,

  // Decimal text for x rounded to 6 places, without jsonnet's 17-digit
  // floats (0.99 manifests as 0.98999999999999999 otherwise).
  local decimal(x) =
    local n = std.round(std.abs(x) * 1e6);
    local whole = std.floor(n / 1e6);
    local frac = std.toString(1e6 + n % 1e6)[1:];  // zero-padded to 6 digits
    local trim(s) = if std.endsWith(s, '0') then trim(s[:std.length(s) - 1]) else s;
    (if x < 0 then '-' else '') + std.toString(whole) + (if trim(frac) == '' then '' else '.' + trim(frac)),

  // The le label value as Prometheus 3 stores it: the shortest decimal,
  // with ".0" on whole numbers.
  local leValue(sec) =
    local d = decimal(sec);
    if std.member(d, '.') then d else d + '.0',

  // pg_stat_monitor's histogram range edges in seconds, computed as
  // histogram_bucket_boundary() in pg_stat_monitor.c (2.x) does and
  // rounded to the microsecond, as range() prints them in ms with 3
  // decimals and the exporter turns them into le labels.
  local maxTime = 50000000,  // HISTOGRAM_MAX_TIME, ms
  local total = h.buckets + (if h.max < maxTime then 1 else 0) + (if h.min > 0 then 1 else 0),
  local size = std.log(h.max - h.min) / h.buckets,
  local edgeMs(i) =
    if h.min > 0 && i == 0 then h.min
    else h.min + std.exp(size * (i + (if h.min == 0 then 1 else 0))),
  local edges = [std.round(edgeMs(i) * 1000) / 1e6 for i in std.range(0, total - 2)],

  // The edge equal to threshold (to the microsecond), or a build error
  // naming the nearest edges.
  local edgeFor(slo) =
    local t = slo.threshold;
    local match = [e for e in edges if std.abs(e - t) < 5e-7];
    local below = [e for e in edges if e < t];
    local above = [e for e in edges if e > t];
    if std.length(match) == 1 then match[0]
    else error (
      'SLO %s: threshold %s s is not a pg_stat_monitor histogram edge for pgsm_histogram_min=%s, _max=%s, _buckets=%s. Nearest edges: %s s and %s s. Use one of them, or change pgsmHistogram to match your server.'
      % [slo.name, decimal(t), decimal(h.min), decimal(h.max), h.buckets,
         if below == [] then 'none' else decimal(below[std.length(below) - 1]),
         if above == [] then 'none' else decimal(above[0])]
    ),

  local defaults = { source: 'workload', window: '28d', labels: {}, description: '' },
  local metricFor(source) =
    if source == 'workload' then 'pg_stat_monitor_workload_latency_seconds'
    else if source == 'query' then 'pg_stat_monitor_query_latency_seconds'
    else error 'SLO source must be "workload" or "query", not "%s"' % source,

  local check(slo) =
    assert std.isString(slo.name) && std.length(slo.name) > 0 : 'every SLO needs a name';
    assert std.isString(slo.selector) && slo.selector != '' : 'SLO %s needs a selector: a workload label such as route="/checkout"' % slo.name;
    assert slo.target > 0 && slo.target < 1 : 'SLO %s: target is a ratio between 0 and 1, such as 0.99' % slo.name;
    slo,

  // Each SLO with its defaults and the derived PromQL pieces.
  local slos = [
    local s = check(defaults + slo);
    local sel = std.join(', ', std.filter(function(m) m != '', [c.pgsmSelector, s.selector]));
    local metric = metricFor(s.source);
    s {
      edge:: edgeFor(s),
      le:: leValue(self.edge),
      goodSeries:: '%s_bucket{%s, le="%s"}' % [metric, sel, self.le],
      totalSeries:: '%s_count{%s}' % [metric, sel],
      budget:: decimal(1 - s.target),  // allowed bad ratio, e.g. 0.01
      objectivePercent:: decimal(s.target * 100),
      ruleLabels:: { slo: s.name },
    }
    for slo in c.slos
  ],

  local windows = ['5m', '30m', '1h', '2h', '6h', '1d', '3d'],

  // Burn rates and windows from the SRE workbook for a 30-day SLO: page
  // when 2% of the budget burns in an hour or 5% in six; open a ticket
  // when 10% burns in a day or in three.
  local burn(slo, factor, long, short) =
    'pgsm:slo_errors:ratio_rate%(long)s{slo="%(slo)s"} > (%(f)s * %(b)s)\nand\npgsm:slo_errors:ratio_rate%(short)s{slo="%(slo)s"} > (%(f)s * %(b)s)'
    % { long: long, short: short, slo: slo.name, f: factor, b: slo.budget },

  local runbook(name) = c.runbookURL + std.asciiLower(name),
  local what(slo) = '%s%% of statements under %s ms' % [slo.objectivePercent, decimal(slo.edge * 1000)],

  prometheusRules+:: if slos == [] then {} else {
    groups+: [{
      name: 'pgsm_exporter.slo.rules',
      rules: std.flattenArrays([
        [
          {
            // Statements that took longer than the threshold, as a share
            // of all statements, over each burn-rate window.
            record: 'pgsm:slo_errors:ratio_rate' + w,
            expr: '1 - (sum(rate(%s[%s])) / sum(rate(%s[%s])))' % [slo.goodSeries, w, slo.totalSeries, w],
            labels: slo.ruleLabels,
          }
          for w in windows
        ] + [
          {
            record: 'pgsm:slo_good:rate5m',
            expr: 'sum(rate(%s[5m]))' % slo.goodSeries,
            labels: slo.ruleLabels,
          },
          {
            record: 'pgsm:slo_total:rate5m',
            expr: 'sum(rate(%s[5m]))' % slo.totalSeries,
            labels: slo.ruleLabels,
          },
          {
            record: 'pgsm:slo_objective:ratio',
            expr: 'vector(%s)' % decimal(slo.target),
            labels: slo.ruleLabels,
          },
          {
            // Share of the error budget left over the SLO window: 1 is
            // untouched, 0 is spent, below 0 is overspent. Summing the
            // recorded 5m rates weights every period by its traffic and
            // is far cheaper than rate() over the whole window.
            record: 'pgsm:slo_error_budget_remaining:ratio',
            expr: |||
              1 - (
                1 - sum_over_time(pgsm:slo_good:rate5m{slo="%(slo)s"}[%(w)s]) / sum_over_time(pgsm:slo_total:rate5m{slo="%(slo)s"}[%(w)s])
              ) / %(b)s
            ||| % { slo: slo.name, w: slo.window, b: slo.budget },
            labels: slo.ruleLabels,
          },
        ]
        for slo in slos
      ]),
    }],
  },

  prometheusAlerts+:: if slos == [] then {} else {
    groups+: [{
      name: 'pgsm_exporter.slo',
      rules: std.flattenArrays([
        [
          {
            alert: 'PgStatMonitorLatencySLOFastBurn',
            expr: '(\n%s\n)\nor\n(\n%s\n)\n' % [burn(slo, 14.4, '1h', '5m'), burn(slo, 6, '6h', '30m')],
            labels: slo.labels + slo.ruleLabels + { severity: 'critical' },
            annotations: {
              runbook_url: runbook('PgStatMonitorLatencySLOFastBurn'),
              summary: 'Latency SLO %s is burning its error budget fast' % slo.name,
              description: 'Objective: %s over %s. {{ $value | humanizePercentage }} of statements are slower than that; at this rate the whole budget is gone in under 5 days.' % [what(slo), slo.window],
            },
          },
          {
            alert: 'PgStatMonitorLatencySLOSlowBurn',
            expr: '(\n%s\n)\nor\n(\n%s\n)\n' % [burn(slo, 3, '1d', '2h'), burn(slo, 1, '3d', '6h')],
            labels: slo.labels + slo.ruleLabels + { severity: 'warning' },
            annotations: {
              runbook_url: runbook('PgStatMonitorLatencySLOSlowBurn'),
              summary: 'Latency SLO %s is burning its error budget' % slo.name,
              description: 'Objective: %s over %s. {{ $value | humanizePercentage }} of statements are slower than that; the budget will not last the window at this rate.' % [what(slo), slo.window],
            },
          },
          {
            // An SLO whose selector matches nothing reports no errors.
            // Say so instead: the workload was renamed, moved under
            // __other__ by --pgsm.group-by-limit, or (source "query") its
            // queryid changed after an upgrade or a schema change.
            alert: 'PgStatMonitorLatencySLONoTraffic',
            expr: 'absent(%(t)s) or sum(rate(%(t)s[1h])) == 0' % { t: slo.totalSeries },
            'for': '1h',
            labels: slo.labels + slo.ruleLabels + { severity: 'info' },
            annotations: {
              runbook_url: runbook('PgStatMonitorLatencySLONoTraffic'),
              summary: 'Latency SLO %s has seen no statements for an hour' % slo.name,
              description: 'Its selector %s matches no traffic, so its burn-rate alerts cannot fire.' % slo.totalSeries,
            },
          },
        ]
        for slo in slos
      ]),
    }],
  },

  // The same SLOs as a Sloth spec (sloth.dev, prometheus/v1). Sloth
  // generates its own recording rules and alerts from it.
  slothSpecs+:: if slos == [] then {} else {
    version: 'prometheus/v1',
    service: c.sloService,
    labels: c.sloLabels,
    slos: [
      {
        name: slo.name,
        objective: std.parseJson(slo.objectivePercent),
        description: if slo.description != '' then slo.description else what(slo),
        labels: slo.labels,
        sli: {
          events: {
            error_query: 'sum(rate(%(t)s[{{.window}}])) - sum(rate(%(g)s[{{.window}}]))' % { t: slo.totalSeries, g: slo.goodSeries },
            total_query: 'sum(rate(%s[{{.window}}]))' % slo.totalSeries,
          },
        },
        alerting: {
          name: 'PgStatMonitorLatencySLO',
          labels: slo.ruleLabels,
          annotations: { summary: 'Latency SLO %s is burning its error budget' % slo.name },
          page_alert: { labels: { severity: 'critical' } },
          ticket_alert: { labels: { severity: 'warning' } },
        },
      }
      for slo in slos
    ],
  },

  // The same SLOs as Pyrra ServiceLevelObjective resources (pyrra.dev).
  pyrraSpecs+:: [
    {
      apiVersion: 'pyrra.dev/v1alpha1',
      kind: 'ServiceLevelObjective',
      metadata: { name: slo.name, labels: c.sloLabels + slo.labels },
      spec: {
        target: slo.objectivePercent,
        window: slo.window,
        description: if slo.description != '' then slo.description else what(slo),
        indicator: {
          latency: {
            success: { metric: slo.goodSeries },
            total: { metric: slo.totalSeries },
          },
        },
      },
    }
    for slo in slos
  ],

  // For tests and docs: the edges the threshold is checked against.
  sloHistogramEdges:: [leValue(e) for e in edges],
}
