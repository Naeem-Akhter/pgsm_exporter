// Recording rules for the expensive queries dashboards and alerts use.
{
  local c = $._config,
  local sel = c.pgsmSelector,
  local by = c.instanceLabels,

  prometheusRules+:: {
    groups+: [{
      name: 'pgsm_exporter.rules',
      rules: [
        {
          // Execution seconds per second, per query: its share of the load.
          record: 'pgsm:query_exec_time_seconds:rate5m',
          expr: 'sum by (%s, datname, username, queryid) (rate(%s_query_exec_time_seconds_total{%s}[5m]))' % [by, c.querySource, sel],
        },
      ] + [
        {
          record: 'pgsm:query_latency_seconds:p%s_5m' % q,
          expr: 'histogram_quantile(0.%s, sum by (%s, datname, username, queryid, le) (rate(pg_stat_monitor_query_latency_seconds_bucket{%s}[5m])))' % [q, by, sel],
        }
        for q in ['50', '95', '99']
      ] + [
        {
          record: 'pgsm:errors:rate5m',
          expr: 'sum by (%s, sqlcode) (rate(pg_stat_monitor_errors_total{%s}[5m]))' % [by, sel],
        },
        {
          // Average active sessions per wait event type (wait_sampling module).
          record: 'pgsm:wait_sampling_active_sessions:rate5m',
          expr: 'sum by (%s, event_type) (rate(pg_wait_sampling_seconds_total{%s}[5m]))' % [by, sel],
        },
      ],
    }],
  },
}
