{
  _config+:: {
    // Label matchers for the exporter's series, e.g. 'job="pgsm"'.
    // Empty matches every series, which suits a Prometheus that only
    // scrapes pgsm_exporter.
    pgsmSelector: '',

    // Where per-query counters come from: 'pg_stat_monitor' (the core)
    // or 'pg_stat_statements' (--collector.pg_stat_statements). Both
    // export the same suffixes and labels under their own prefix; latency
    // histograms, errors and plan changes exist only with pg_stat_monitor.
    querySource: 'pg_stat_monitor',

    // Labels that identify one PostgreSQL instance in your setup.
    instanceLabels: 'instance',

    // Base URL of the runbooks.
    runbookURL: 'https://naeem-akhter.github.io/pgsm_exporter/runbooks/#',

    // Thresholds.
    latencyRegressionFactor: 3,  // p99 vs one day earlier
    latencyRegressionMinShare: 0.01,  // of the instance's execution time
    planChangeSlowerFactor: 2,  // p99 vs one hour earlier, after a plan change
    minCallsPerSecond: 0.1,  // ignore queries that rarely run
    errorRatePerSecond: 1,
    lockWaitSeconds: 60,
    xidAgeWarning: 1000000000,  // health module; the server stops near 2^31
    connectionsUsedRatio: 0.9,  // health module

    dashboardUID: 'pgsm-exporter',
    dashboardTitle: 'pg_stat_monitor (pgsm_exporter)',
  },
}
