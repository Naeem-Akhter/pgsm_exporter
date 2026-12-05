// Alerting rules. docs/alerts.yml and the Helm chart's copy are
// generated from this file: edit here, then run `make -C mixin`.
{
  local c = $._config,
  local sel = c.pgsmSelector,
  local by = c.instanceLabels,
  local runbook(name) = c.runbookURL + std.asciiLower(name),
  local p99(window, offset='') =
    'histogram_quantile(0.99, sum by (%s, datname, username, queryid, le) (rate(pg_stat_monitor_query_latency_seconds_bucket{%s}[%s]%s)))'
    % [by, sel, window, (if offset != '' then ' offset ' + offset else '')],

  prometheusAlerts+:: {
    groups+: [{
      name: 'pgsm_exporter',
      rules: [
        {
          alert: 'PgsmExporterPostgresDown',
          expr: 'pg_up{%s} == 0' % sel,
          'for': '2m',
          labels: { severity: 'critical' },
          annotations: {
            runbook_url: runbook('PgsmExporterPostgresDown'),
            summary: 'pgsm_exporter cannot reach PostgreSQL on {{ $labels.instance }}',
          },
        },
        {
          alert: 'PgStatMonitorNotInstalled',
          expr: 'pg_stat_monitor_installed{%s} == 0' % sel,
          'for': '5m',
          labels: { severity: 'warning' },
          annotations: {
            runbook_url: runbook('PgStatMonitorNotInstalled'),
            summary: 'pg_stat_monitor is not installed in the database pgsm_exporter connects to on {{ $labels.instance }}',
          },
        },
        {
          // pg_stat_monitor overwrote buckets before the exporter read
          // them, so the query counters undercount for that period.
          alert: 'PgStatMonitorMissedBuckets',
          expr: 'increase(pgsm_exporter_missed_buckets_total{%s}[30m]) > 0' % sel,
          labels: { severity: 'warning' },
          annotations: {
            runbook_url: runbook('PgStatMonitorMissedBuckets'),
            summary: 'pgsm_exporter missed {{ $value | humanize }} pg_stat_monitor buckets on {{ $labels.instance }}',
            description: 'Statistics from those buckets are lost. The exporter was down or could not reach PostgreSQL for longer than pgsm_max_buckets x pgsm_bucket_time.',
          },
        },
        {
          // The 99th percentile of a query is several times its own value
          // a day earlier. The query must have run often enough in both
          // windows for both percentiles to mean something, and take a
          // real share of the database's execution time, so a rarely used
          // query that got slower does not page anyone.
          alert: 'PgStatMonitorQueryLatencyRegression',
          expr: |||
            (
              %(now)s
              > %(factor)s *
              %(before)s
            )
            and on (%(by)s, datname, username, queryid)
              sum by (%(by)s, datname, username, queryid) (rate(pg_stat_monitor_query_calls_total{%(sel)s}[15m])) > %(calls)s
            and on (%(by)s, datname, username, queryid)
              sum by (%(by)s, datname, username, queryid) (rate(pg_stat_monitor_query_calls_total{%(sel)s}[15m] offset 1d)) > %(calls)s
            and on (%(by)s, datname, username, queryid)
              (
                sum by (%(by)s, datname, username, queryid) (rate(pg_stat_monitor_query_exec_time_seconds_total{%(sel)s}[15m]))
                / on (%(by)s) group_left
                sum by (%(by)s) (rate(pg_stat_monitor_query_exec_time_seconds_total{%(sel)s}[15m]))
              ) > %(share)s
          ||| % { now: p99('15m'), before: p99('15m', '1d'), factor: c.latencyRegressionFactor, by: by, sel: sel, calls: c.minCallsPerSecond, share: c.latencyRegressionMinShare },
          'for': '15m',
          labels: { severity: 'warning' },
          annotations: {
            runbook_url: runbook('PgStatMonitorQueryLatencyRegression'),
            summary: 'p99 latency of query {{ $labels.queryid }} in {{ $labels.datname }} is %sx higher than a day ago' % c.latencyRegressionFactor,
            description: 'Now {{ $value | humanizeDuration }}. The exporter names the likely cause (plan, rows, cache, load) at /api/v1/compare, and shows the SQL at /api/v1/queries/{{ $labels.queryid }}.',
          },
        },
        {
          // A query got a new plan and its p99 rose compared with an hour
          // earlier. Needs pg_stat_monitor.pgsm_enable_query_plan = on.
          alert: 'PgStatMonitorPlanChangeSlower',
          expr: |||
            (
              %(now)s
              > %(factor)s *
              %(before)s
            )
            and on (%(by)s, datname, username, queryid)
              increase(pg_stat_monitor_query_plan_changes_total{%(sel)s}[1h]) > 0
          ||| % { now: p99('15m'), before: p99('15m', '1h'), factor: c.planChangeSlowerFactor, by: by, sel: sel },
          labels: { severity: 'warning' },
          annotations: {
            runbook_url: runbook('PgStatMonitorPlanChangeSlower'),
            summary: 'Query {{ $labels.queryid }} in {{ $labels.datname }} changed plan and its p99 latency rose %sx' % c.planChangeSlowerFactor,
            description: 'Now {{ $value | humanizeDuration }}. Compare plans with SELECT DISTINCT query_plan FROM pg_stat_monitor WHERE queryid = {{ $labels.queryid }}.',
          },
        },
        {
          alert: 'PgStatMonitorErrorRate',
          expr: 'sum by (%s, sqlcode) (rate(pg_stat_monitor_errors_total{%s}[5m])) > %s' % [by, sel, c.errorRatePerSecond],
          'for': '10m',
          labels: { severity: 'warning' },
          annotations: {
            runbook_url: runbook('PgStatMonitorErrorRate'),
            summary: 'More than %s failed statement per second with SQLSTATE {{ $labels.sqlcode }} on {{ $labels.instance }}' % c.errorRatePerSecond,
          },
        },
        {
          // Deadlocks (40P01) are worth hearing about even at a low rate.
          alert: 'PgStatMonitorDeadlocks',
          expr: 'sum by (%s) (increase(pg_stat_monitor_errors_total{%s}[15m])) > 0' % [by, std.join(',', std.filter(function(s) s != '', [sel, 'sqlcode="40P01"']))],
          labels: { severity: 'warning' },
          annotations: {
            runbook_url: runbook('PgStatMonitorDeadlocks'),
            summary: 'Deadlocks on {{ $labels.instance }}',
          },
        },
        {
          // Needs --collector.activity. blocking_state="idle in
          // transaction" means an application left a transaction open.
          alert: 'PgLocksBlockedTooLong',
          expr: 'max by (%s, datname, blocking_queryid, blocking_state) (pg_locks_blocked_max_wait_seconds{%s}) > %s' % [by, sel, c.lockWaitSeconds],
          'for': '2m',
          labels: { severity: 'warning' },
          annotations: {
            runbook_url: runbook('PgLocksBlockedTooLong'),
            summary: 'Sessions in {{ $labels.datname }} have waited {{ $value | humanizeDuration }} for a lock held by query {{ $labels.blocking_queryid }} ({{ $labels.blocking_state }})',
          },
        },
        {
          // Needs --collector.health. Autovacuum normally freezes rows long
          // before this; something is holding it back.
          alert: 'PgTransactionIDWraparoundRisk',
          expr: 'max by (%s, datname) (pg_database_frozen_xid_age{%s}) > %s' % [by, sel, c.xidAgeWarning],
          'for': '30m',
          labels: { severity: 'warning' },
          annotations: {
            runbook_url: runbook('PgTransactionIDWraparoundRisk'),
            summary: 'Database {{ $labels.datname }} on {{ $labels.instance }} has unfrozen transaction IDs {{ $value | humanize }} old',
          },
        },
        {
          // Needs --collector.health.
          alert: 'PgConnectionsNearMax',
          expr: 'max by (%(by)s) (pg_connections{%(sel)s}) / max by (%(by)s) (pg_connections_max{%(sel)s}) > %(ratio)s' % { by: by, sel: sel, ratio: c.connectionsUsedRatio },
          'for': '10m',
          labels: { severity: 'warning' },
          annotations: {
            runbook_url: runbook('PgConnectionsNearMax'),
            summary: '{{ $value | humanizePercentage }} of max_connections in use on {{ $labels.instance }}',
          },
        },
      ],
    }],
  },
}
