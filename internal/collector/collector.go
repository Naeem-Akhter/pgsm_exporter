// Package collector implements a prometheus.Collector that queries
// PostgreSQL and pg_stat_monitor at scrape time.
package collector

import (
	"context"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Config holds the Collector's tunables.
type Config struct {
	TopN          int           // export at most this many queries
	HistogramTopN int           // export latency histograms for at most this many of them
	ErrorsTopN    int           // export per-query error counts for at most this many (query, SQLSTATE) pairs
	IdleTimeout   time.Duration // forget queries inactive for this long
	// RankHalfLife makes the top-N cut follow recent load: execution time
	// counts half as much after each half-life. 0 ranks by total
	// execution time since the exporter started tracking the query.
	RankHalfLife  time.Duration
	ScrapeTimeout time.Duration // max time one scrape may spend in SQL
	// GroupBy lists the workload dimensions (application name, SQL comment
	// keys). Empty disables the workload metrics and their SQL.
	GroupBy []GroupField
	// GroupLimit caps the workload series per scrape; load from groups
	// beyond it is exported under the "__other__" label value.
	GroupLimit int
	// CompareRetention is how long per-query sums are kept per
	// SlotLength slot for CompareWindows; 0 disables the comparison.
	CompareRetention time.Duration
	// CompareBy is the key CompareValues splits queries by, such as an
	// sqlcommenter release key; nil disables it. It needs a Source that
	// implements GroupSource.
	CompareBy *GroupField
	// CompareValues is how many of the most recent values of CompareBy
	// are kept.
	CompareValues int
}

// Collector reads pg_stat_monitor on every scrape. Unlike a stateless
// collector, it keeps running per-query totals between scrapes, because
// pg_stat_monitor only stores per-bucket (per-minute) numbers.
type Collector struct {
	src    Source
	cfg    Config
	logger *slog.Logger

	// mu serializes scrapes: two concurrent scrapes must not both add the
	// same new buckets to the totals.
	mu     sync.Mutex
	totals *totals
	// lastRead is the database time of the last successful bucket read,
	// for detecting buckets overwritten before they were read.
	lastRead time.Time
	// workload holds load per application and SQL comment; nil when
	// Config.GroupBy is empty.
	workload *workloadTotals
	// bounds are the histogram's upper bounds in seconds, read each scrape.
	bounds []float64
	// history keeps per-query sums per slot for CompareWindows; nil when
	// Config.CompareRetention is 0.
	history *history
	// groups keeps per-query totals per value of Config.CompareBy; nil
	// when it is unset or the Source cannot split by it.
	groups *groupHistory

	// missed must survive between scrapes, like scrapeErrors.
	missed prometheus.Counter
	// missedTotal mirrors missed, for Snapshot.
	missedTotal int64
	// version and settings are what the last scrape read, for Snapshot.
	version  string
	settings BucketConfig

	// scrapeErrors must survive between scrapes, so instead of a Desc it
	// is a real CounterVec that this Collector owns and forwards.
	scrapeErrors   *prometheus.CounterVec
	scrapeDuration *prometheus.Desc

	up         *prometheus.Desc
	installed  *prometheus.Desc
	info       *prometheus.Desc
	bucketTime *prometheus.Desc
	maxBuckets *prometheus.Desc
	lastBucket *prometheus.Desc
	tracked    *prometheus.Desc
	calls      *prometheus.Desc
	execTime   *prometheus.Desc
	rows       *prometheus.Desc
	blksHit    *prometheus.Desc
	blksRead   *prometheus.Desc
	latency    *prometheus.Desc
	queryErrs  *prometheus.Desc
	errs       *prometheus.Desc
	trackedErr *prometheus.Desc
	planOn     *prometheus.Desc
	commentsOn *prometheus.Desc
	wlCalls    *prometheus.Desc
	wlExecTime *prometheus.Desc
	wlRows     *prometheus.Desc
	wlTracked  *prometheus.Desc
	wlLatency  *prometheus.Desc
	planChange *prometheus.Desc
	plans      *prometheus.Desc
}

// Values of the "stage" label on pgsm_exporter_scrape_errors_total.
const (
	stagePing     = "ping"
	stageVersion  = "version"
	stageSettings = "settings"
	stageBuckets  = "buckets"
)

// queryLabels are the variable labels on every per-query metric. Their
// number of distinct combinations is capped by Config.TopN.
var queryLabels = []string{"datname", "username", "queryid"}

// New returns a Collector. It does not touch the database.
func New(src Source, cfg Config, logger *slog.Logger) *Collector {
	// desc is a closure: a small local helper that saves repeating
	// prometheus.NewDesc's two trailing arguments.
	desc := func(name, help string, labels []string) *prometheus.Desc {
		return prometheus.NewDesc(name, help, labels, nil)
	}
	sinceStart := " since the exporter started tracking the query."

	scrapeErrors := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pgsm_exporter_scrape_errors_total",
		Help: "Scrape errors, by the stage that failed.",
	}, []string{"stage"})
	// Create every series at 0 up front, so rate() and alerts work
	// before the first error happens.
	for _, s := range []string{stagePing, stageVersion, stageSettings, stageBuckets} {
		scrapeErrors.WithLabelValues(s)
	}

	// Workload metrics: datname plus one label per group-by field.
	wlLabels := []string{"datname"}
	for _, f := range cfg.GroupBy {
		wlLabels = append(wlLabels, f.Label)
	}
	var workload *workloadTotals
	if len(cfg.GroupBy) > 0 {
		workload = newWorkloadTotals(cfg.GroupBy, cfg.GroupLimit)
	}
	wlNote := " by database and --pgsm.group-by fields, since the exporter started."

	// Keep the busiest queries of each closed slot: at least twice the
	// exported top N, so a query near the cut is still compared.
	history := newHistory(cfg.CompareRetention, max(2*cfg.TopN, 100))
	var groups *groupHistory
	if _, ok := src.(GroupSource); ok && cfg.CompareBy != nil {
		groups = &groupHistory{by: *cfg.CompareBy, keep: max(cfg.CompareValues, 2), values: map[string]*valueState{}}
	}

	return &Collector{
		src:      src,
		history:  history,
		groups:   groups,
		workload: workload,
		cfg:      cfg,
		logger:   logger,
		totals:   newTotals(),

		scrapeErrors: scrapeErrors,
		missed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "pgsm_exporter_missed_buckets_total",
			Help: "pg_stat_monitor buckets overwritten before the exporter read them; their statistics are lost.",
		}),
		scrapeDuration: desc("pgsm_exporter_last_scrape_duration_seconds", "How long the last scrape took.", nil),

		up:         desc("pg_up", "Whether the last scrape could reach PostgreSQL (1 = yes, 0 = no).", nil),
		installed:  desc("pg_stat_monitor_installed", "Whether the pg_stat_monitor extension is installed in the connected database.", nil),
		info:       desc("pg_stat_monitor_info", "pg_stat_monitor version, as a label; value is always 1.", []string{"version"}),
		bucketTime: desc("pg_stat_monitor_bucket_duration_seconds", "Length of one pg_stat_monitor bucket (pgsm_bucket_time).", nil),
		maxBuckets: desc("pg_stat_monitor_max_buckets", "Number of buckets pg_stat_monitor keeps (pgsm_max_buckets).", nil),
		lastBucket: desc("pg_stat_monitor_last_bucket_timestamp_seconds", "Start time of the newest completed bucket added to the counters.", nil),
		tracked:    desc("pg_stat_monitor_tracked_queries", "Queries the exporter holds totals for (before the top-N cut).", nil),
		calls:      desc("pg_stat_monitor_query_calls_total", "Number of executions"+sinceStart, queryLabels),
		execTime:   desc("pg_stat_monitor_query_exec_time_seconds_total", "Total execution time"+sinceStart, queryLabels),
		rows:       desc("pg_stat_monitor_query_rows_total", "Rows returned or affected"+sinceStart, queryLabels),
		blksHit:    desc("pg_stat_monitor_query_shared_blks_hit_total", "Shared buffer hits"+sinceStart, queryLabels),
		blksRead:   desc("pg_stat_monitor_query_shared_blks_read_total", "Shared blocks read from disk or OS cache"+sinceStart, queryLabels),
		queryErrs:  desc("pg_stat_monitor_query_errors_total", "Executions that failed with ERROR or worse, by SQLSTATE"+sinceStart, append(queryLabels[:len(queryLabels):len(queryLabels)], "sqlcode")),
		errs:       desc("pg_stat_monitor_errors_total", "Executions of any query that failed with ERROR or worse, by SQLSTATE, since the exporter started.", []string{"sqlcode"}),
		trackedErr: desc("pg_stat_monitor_tracked_query_errors", "(query, SQLSTATE) pairs the exporter holds error counts for (before the top-N cut).", nil),
		planOn:     desc("pg_stat_monitor_query_plan_capture_enabled", "Whether pg_stat_monitor captures query plans (pgsm_enable_query_plan); plan metrics need it.", nil),
		commentsOn: desc("pg_stat_monitor_comments_capture_enabled", "Whether pg_stat_monitor keeps SQL comments (pgsm_extract_comments); group-by comment keys need it.", nil),
		wlCalls:    desc("pg_stat_monitor_workload_calls_total", "Executions of all queries"+wlNote, wlLabels),
		wlExecTime: desc("pg_stat_monitor_workload_exec_time_seconds_total", "Execution time of all queries"+wlNote, wlLabels),
		wlRows:     desc("pg_stat_monitor_workload_rows_total", "Rows returned or affected by all queries"+wlNote, wlLabels),
		wlTracked:  desc("pg_stat_monitor_tracked_workload_groups", "Workload groups with a series of their own (at most --pgsm.group-by-limit).", nil),
		wlLatency:  desc("pg_stat_monitor_workload_latency_seconds", "Execution time per call of all queries, as pg_stat_monitor's histogram,"+wlNote, wlLabels),
		planChange: desc("pg_stat_monitor_query_plan_changes_total", "Times the plan a query used most in a bucket differed from the bucket before"+sinceStart, queryLabels),
		plans:      desc("pg_stat_monitor_query_plans", "Distinct plans seen for the query, ignoring constants (at most 64)"+sinceStart, queryLabels),
		latency:    desc("pg_stat_monitor_query_latency_seconds", "Execution time per call, as pg_stat_monitor's histogram"+sinceStart, queryLabels),
	}
}

// Describe sends every Desc this Collector can produce. The registry
// calls it once, at registration, to check for duplicate metric names.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		c.scrapeDuration, c.up, c.installed, c.info, c.bucketTime, c.maxBuckets, c.lastBucket, c.tracked,
		c.calls, c.execTime, c.rows, c.blksHit, c.blksRead, c.latency,
		c.queryErrs, c.errs, c.trackedErr, c.planOn, c.planChange, c.plans, c.commentsOn,
	} {
		ch <- d
	}
	c.scrapeErrors.Describe(ch)
	c.missed.Describe(ch)
	if c.workload != nil {
		for _, d := range []*prometheus.Desc{c.wlCalls, c.wlExecTime, c.wlRows, c.wlTracked, c.wlLatency} {
			ch <- d
		}
	}
}

// Collect runs on every scrape of /metrics.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	start := time.Now()
	// Deferred calls run when Collect returns, by any of its return
	// statements, so these two metrics are always sent last.
	defer func() {
		ch <- prometheus.MustNewConstMetric(c.scrapeDuration, prometheus.GaugeValue,
			time.Since(start).Seconds())
		c.scrapeErrors.Collect(ch)
		c.missed.Collect(ch)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.ScrapeTimeout)
	defer cancel()

	st := c.Refresh(ctx)
	if !st.Reachable {
		ch <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 1)
	if !st.Checked {
		return
	}
	if st.Version == "" {
		ch <- prometheus.MustNewConstMetric(c.installed, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.installed, prometheus.GaugeValue, 1)
	ch <- prometheus.MustNewConstMetric(c.info, prometheus.GaugeValue, 1, st.Version)
	if cfg := st.Settings; cfg != nil {
		ch <- prometheus.MustNewConstMetric(c.bucketTime, prometheus.GaugeValue, cfg.Duration.Seconds())
		ch <- prometheus.MustNewConstMetric(c.maxBuckets, prometheus.GaugeValue, float64(cfg.MaxBuckets))
		ch <- prometheus.MustNewConstMetric(c.planOn, prometheus.GaugeValue, boolValue(cfg.PlanCapture))
		ch <- prometheus.MustNewConstMetric(c.commentsOn, prometheus.GaugeValue, boolValue(cfg.CommentsCapture))
	}

	// Even if a step failed, export the unchanged totals. lastBucket did
	// not move, so the next successful refresh picks up the buckets this
	// one could not read (as long as pg_stat_monitor still retains them).
	c.mu.Lock()
	defer c.mu.Unlock()
	c.export(ch)
}

// RefreshStatus says how far a Refresh got.
type RefreshStatus struct {
	Reachable bool          // PostgreSQL answered
	Checked   bool          // the pg_stat_monitor version could be read
	Version   string        // "" if pg_stat_monitor is not installed
	Settings  *BucketConfig // nil if the settings could not be read
	// Err is the first error, already logged and counted in
	// pgsm_exporter_scrape_errors_total.
	Err error
}

// Refresh reads pg_stat_monitor and adds newly completed buckets to the
// totals. Collect calls it on every scrape; the OpenTelemetry receiver
// calls it on its own schedule and then reads Snapshot.
func (c *Collector) Refresh(ctx context.Context) RefreshStatus {
	var st RefreshStatus
	fail := func(stage, msg string, err error) RefreshStatus {
		c.fail(stage, msg, err)
		st.Err = err
		return st
	}

	if err := c.src.Ping(ctx); err != nil {
		return fail(stagePing, "cannot reach PostgreSQL", err)
	}
	st.Reachable = true

	version, err := c.src.PGSMVersion(ctx)
	if err != nil {
		return fail(stageVersion, "cannot check for pg_stat_monitor", err)
	}
	st.Checked, st.Version = true, version
	if version == "" {
		return st
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.version = version

	cfg, err := c.src.BucketConfig(ctx)
	if err != nil {
		return fail(stageSettings, "cannot read pg_stat_monitor settings", err)
	}
	c.settings = cfg
	st.Settings = &cfg

	bounds, err := c.src.HistogramBounds(ctx)
	if err != nil {
		return fail(stageSettings, "cannot read pg_stat_monitor histogram ranges", err)
	}
	c.bounds = bounds

	if err := c.ingest(ctx); err != nil {
		return fail(stageBuckets, "cannot read pg_stat_monitor buckets", err)
	}
	if n := missedBuckets(c.lastRead, cfg.Now, cfg); n > 0 {
		c.logger.Warn("pg_stat_monitor overwrote buckets before they were read; their statistics are lost",
			"buckets", n, "since", c.lastRead, "retention", time.Duration(cfg.MaxBuckets)*cfg.Duration)
		c.missed.Add(float64(n))
		c.missedTotal += n
	}
	c.lastRead = cfg.Now
	return st
}

// fail logs a scrape error and counts it under the given stage.
// CounterVec is safe for concurrent use, so no lock is needed.
func (c *Collector) fail(stage, msg string, err error) {
	c.logger.Error(msg, "stage", stage, "err", err)
	c.scrapeErrors.WithLabelValues(stage).Inc()
}

// ingest adds newly completed buckets to the totals. Callers hold c.mu.
func (c *Collector) ingest(ctx context.Context) error {
	after := c.totals.lastBucket
	stats, err := c.src.CompletedBuckets(ctx, after)
	if err != nil {
		return err
	}
	// Read the errors of exactly the buckets just read, before adding
	// anything, so a failure here leaves the totals untouched and both
	// reads are retried together next time.
	upTo := after
	for _, s := range stats {
		if s.LastBucket.After(upTo) {
			upTo = s.LastBucket
		}
	}
	var errs []ErrorStat
	var plans []PlanStat
	var workload []WorkloadStat
	var grouped []GroupedQueryStat
	if upTo.After(after) {
		if errs, err = c.src.CompletedErrors(ctx, after, upTo); err != nil {
			return err
		}
		if plans, err = c.src.CompletedPlans(ctx, after, upTo); err != nil {
			return err
		}
		if c.workload != nil {
			if workload, err = c.src.CompletedWorkload(ctx, after, upTo); err != nil {
				return err
			}
		}
		if c.groups != nil {
			if grouped, err = c.src.(GroupSource).CompletedQueryGroups(ctx, after, upTo, c.groups.by); err != nil {
				return err
			}
		}
	}
	c.totals.add(stats)
	c.totals.addErrors(errs)
	c.totals.addPlans(plans)
	c.totals.evictIdle(c.cfg.IdleTimeout)
	if c.history != nil {
		c.history.add(stats)
	}
	if c.groups != nil {
		c.groups.add(grouped)
	}
	if c.workload != nil {
		c.workload.add(workload)
		c.workload.evictIdle(c.totals.lastBucket.Add(-c.cfg.IdleTimeout))
	}
	return nil
}

// export sends the totals as metrics. Callers hold c.mu.
func (c *Collector) export(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(c.tracked, prometheus.GaugeValue,
		float64(len(c.totals.byQuery)))
	if c.totals.lastBucket.IsZero() {
		return // nothing ingested yet
	}
	ch <- prometheus.MustNewConstMetric(c.lastBucket, prometheus.GaugeValue,
		float64(c.totals.lastBucket.Unix()))

	ch <- prometheus.MustNewConstMetric(c.trackedErr, prometheus.GaugeValue,
		float64(len(c.totals.byError)))
	for code, n := range c.totals.bySQLCode {
		ch <- prometheus.MustNewConstMetric(c.errs, prometheus.CounterValue, float64(n), code)
	}
	for _, e := range c.totals.topErrors(c.cfg.ErrorsTopN) {
		ch <- prometheus.MustNewConstMetric(c.queryErrs, prometheus.CounterValue, float64(e.Count),
			e.Datname, e.Username, strconv.FormatInt(e.QueryID, 10), e.SQLCode)
	}

	if c.workload != nil {
		ch <- prometheus.MustNewConstMetric(c.wlTracked, prometheus.GaugeValue, float64(len(c.workload.groups)))
		for _, w := range c.workload.series() {
			ch <- prometheus.MustNewConstMetric(c.wlCalls, prometheus.CounterValue, float64(w.stat.Calls), w.labels...)
			ch <- prometheus.MustNewConstMetric(c.wlExecTime, prometheus.CounterValue, w.stat.ExecTimeMillis/1000, w.labels...)
			ch <- prometheus.MustNewConstMetric(c.wlRows, prometheus.CounterValue, float64(w.stat.Rows), w.labels...)
			c.exportHistogram(ch, c.wlLatency, w.stat.Resp, w.stat.ExecTimeMillis, w.labels)
		}
	}

	top := c.totals.top(c.cfg.TopN)
	c.totals.markExported(top)
	for i, q := range top {
		// Label values, in the same order as queryLabels.
		lv := []string{q.Datname, q.Username, strconv.FormatInt(q.QueryID, 10)}
		counter := func(d *prometheus.Desc, v float64) {
			ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, v, lv...)
		}
		counter(c.calls, float64(q.Calls))
		counter(c.execTime, q.ExecTimeMillis/1000) // Prometheus convention: seconds
		counter(c.rows, float64(q.Rows))
		counter(c.blksHit, float64(q.SharedBlksHit))
		counter(c.blksRead, float64(q.SharedBlksRead))
		if p, ok := c.totals.byPlan[queryKey{q.Datname, q.Username, q.QueryID}]; ok {
			counter(c.planChange, float64(p.changes))
			ch <- prometheus.MustNewConstMetric(c.plans, prometheus.GaugeValue, float64(len(p.shapes)), lv...)
		}
		if i < c.cfg.HistogramTopN {
			c.exportHistogram(ch, c.latency, q.Resp, q.ExecTimeMillis, lv)
		}
	}
}

// exportHistogram sends a latency histogram. pg_stat_monitor counts calls
// per range; Prometheus buckets are cumulative ("le": at most this long).
// The sum is the total execution time, so the histogram's _sum/_count is
// the mean, as with the exec time and calls counters.
func (c *Collector) exportHistogram(ch chan<- prometheus.Metric, d *prometheus.Desc, resp []int64, execMillis float64, lv []string) {
	if len(resp) == 0 || len(resp) != len(c.bounds) {
		return // not seen yet, or counted under other histogram settings
	}
	buckets := make(map[float64]uint64, len(c.bounds))
	var cum uint64
	for i, n := range resp {
		cum += uint64(n)
		if !math.IsInf(c.bounds[i], 1) { // +Inf is implied by the count
			buckets[c.bounds[i]] = cum
		}
	}
	ch <- prometheus.MustNewConstHistogram(d, cum, execMillis/1000, buckets, lv...)
}

// boolValue turns a setting into a 0/1 gauge value.
func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// TrackedQuery summarizes one tracked query for the JSON API.
type TrackedQuery struct {
	Datname, Username string
	QueryID           int64
	Calls             int64
	ExecTimeSeconds   float64
	PlanChanges       int64
}

// TopQueries returns the n tracked queries with the most execution time,
// the same ranking as the exported metrics.
func (c *Collector) TopQueries(n int) []TrackedQuery {
	c.mu.Lock()
	defer c.mu.Unlock()
	top := c.totals.top(n)
	out := make([]TrackedQuery, 0, len(top))
	for _, q := range top {
		t := TrackedQuery{Datname: q.Datname, Username: q.Username, QueryID: q.QueryID,
			Calls: q.Calls, ExecTimeSeconds: q.ExecTimeMillis / 1000}
		if p, ok := c.totals.byPlan[queryKey{q.Datname, q.Username, q.QueryID}]; ok {
			t.PlanChanges = p.changes
		}
		out = append(out, t)
	}
	return out
}
