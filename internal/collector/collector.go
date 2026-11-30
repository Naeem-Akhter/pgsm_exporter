// Package collector implements a prometheus.Collector that queries
// PostgreSQL and pg_stat_monitor at scrape time.
package collector

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Config holds the Collector's tunables.
type Config struct {
	TopN          int           // export at most this many queries
	IdleTimeout   time.Duration // forget queries inactive for this long
	ScrapeTimeout time.Duration // max time one scrape may spend in SQL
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

	up         *prometheus.Desc
	installed  *prometheus.Desc
	info       *prometheus.Desc
	lastBucket *prometheus.Desc
	tracked    *prometheus.Desc
	calls      *prometheus.Desc
	execTime   *prometheus.Desc
	rows       *prometheus.Desc
	blksHit    *prometheus.Desc
	blksRead   *prometheus.Desc
}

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

	return &Collector{
		src:    src,
		cfg:    cfg,
		logger: logger,
		totals: newTotals(),

		up:         desc("pg_up", "Whether the last scrape could reach PostgreSQL (1 = yes, 0 = no).", nil),
		installed:  desc("pg_stat_monitor_installed", "Whether the pg_stat_monitor extension is installed in the connected database.", nil),
		info:       desc("pg_stat_monitor_info", "pg_stat_monitor version, as a label; value is always 1.", []string{"version"}),
		lastBucket: desc("pg_stat_monitor_last_bucket_timestamp_seconds", "Start time of the newest completed bucket added to the counters.", nil),
		tracked:    desc("pg_stat_monitor_tracked_queries", "Queries the exporter holds totals for (before the top-N cut).", nil),
		calls:      desc("pg_stat_monitor_query_calls_total", "Number of executions"+sinceStart, queryLabels),
		execTime:   desc("pg_stat_monitor_query_exec_time_seconds_total", "Total execution time"+sinceStart, queryLabels),
		rows:       desc("pg_stat_monitor_query_rows_total", "Rows returned or affected"+sinceStart, queryLabels),
		blksHit:    desc("pg_stat_monitor_query_shared_blks_hit_total", "Shared buffer hits"+sinceStart, queryLabels),
		blksRead:   desc("pg_stat_monitor_query_shared_blks_read_total", "Shared blocks read from disk or OS cache"+sinceStart, queryLabels),
	}
}

// Describe sends every Desc this Collector can produce. The registry
// calls it once, at registration, to check for duplicate metric names.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		c.up, c.installed, c.info, c.lastBucket, c.tracked,
		c.calls, c.execTime, c.rows, c.blksHit, c.blksRead,
	} {
		ch <- d
	}
}

// Collect runs on every scrape of /metrics.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.cfg.ScrapeTimeout)
	defer cancel()

	if err := c.src.Ping(ctx); err != nil {
		c.logger.Error("cannot reach PostgreSQL", "err", err)
		ch <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 1)

	version, err := c.src.PGSMVersion(ctx)
	if err != nil {
		c.logger.Error("cannot check for pg_stat_monitor", "err", err)
		return
	}
	if version == "" {
		ch <- prometheus.MustNewConstMetric(c.installed, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.installed, prometheus.GaugeValue, 1)
	ch <- prometheus.MustNewConstMetric(c.info, prometheus.GaugeValue, 1, version)

	c.mu.Lock()
	defer c.mu.Unlock()

	// If this fails we still export the unchanged totals. lastBucket did
	// not move, so the next successful scrape picks up the missed buckets
	// (as long as pg_stat_monitor still retains them).
	if err := c.ingest(ctx); err != nil {
		c.logger.Error("cannot read pg_stat_monitor buckets", "err", err)
	}
	c.export(ch)
}

// ingest adds newly completed buckets to the totals. Callers hold c.mu.
func (c *Collector) ingest(ctx context.Context) error {
	stats, err := c.src.CompletedBuckets(ctx, c.totals.lastBucket)
	if err != nil {
		return err
	}
	c.totals.add(stats)
	c.totals.evictIdle(c.cfg.IdleTimeout)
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

	for _, q := range c.totals.top(c.cfg.TopN) {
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
	}
}
