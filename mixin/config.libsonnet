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

    // Labels that identify one PostgreSQL instance in your setup. target
    // is set by --config.targets and absent otherwise.
    instanceLabels: 'instance, target',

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

    // pg_stat_monitor's histogram settings on your servers, in ms
    // (pgsm_histogram_min, _max, _buckets). Latency SLO thresholds are
    // checked against the range edges they produce. These are the
    // extension's defaults.
    pgsmHistogram: { min: 1, max: 100000, buckets: 20 },

    // Latency SLOs; see docs/slo.md. Each entry:
    //   name:        the slo label on rules and alerts, e.g. 'checkout-latency'
    //   selector:    label matchers on the histogram, e.g. 'route="/checkout"'
    //   threshold:   seconds; must be a histogram range edge (the build
    //                fails with the nearest edges otherwise)
    //   target:      good ratio, e.g. 0.99
    //   window:      SLO window, default '28d'
    //   source:      'workload' (default; pg_stat_monitor_workload_latency_seconds,
    //                needs --pgsm.group-by) or 'query' (one queryid; it
    //                changes on upgrades and schema changes)
    //   labels:      extra labels on the alerts, e.g. { team: 'payments' }
    //   description: optional, for the Sloth and Pyrra specs
    slos: [],
    sloService: 'postgresql',  // Sloth's service name
    sloLabels: {},  // labels on the Sloth spec and the Pyrra resources

    dashboardUID: 'pgsm-exporter',
    dashboardTitle: 'pg_stat_monitor (pgsm_exporter)',
  },
}
