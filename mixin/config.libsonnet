{
  _config+:: {
    // Label matchers for the exporter's series, e.g. 'job="pgsm"'.
    // Empty matches every series, which suits a Prometheus that only
    // scrapes pgsm_exporter.
    pgsmSelector: '',

    // Labels that identify one PostgreSQL instance in your setup.
    instanceLabels: 'instance',

    // Base URL of the runbooks.
    runbookURL: 'https://naeem-akhter.github.io/pgsm_exporter/runbooks/#',

    // Thresholds.
    latencyRegressionFactor: 3,  // p99 vs one day earlier
    planChangeSlowerFactor: 2,  // p99 vs one hour earlier, after a plan change
    minCallsPerSecond: 0.1,  // ignore queries that rarely run
    errorRatePerSecond: 1,
    lockWaitSeconds: 60,

    dashboardUID: 'pgsm-exporter',
    dashboardTitle: 'pg_stat_monitor (pgsm_exporter)',
  },
}
