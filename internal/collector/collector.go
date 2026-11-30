// Package collector implements a prometheus.Collector that queries
// PostgreSQL (and, later, pg_stat_monitor) at scrape time.
package collector

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// namespace is the common prefix for every metric this exporter emits.
const namespace = "pg"

// Collector holds what it needs to run queries plus the metric
// descriptions (Desc) it can emit. It keeps no metric values between
// scrapes: every Collect() reads fresh data from the database.
type Collector struct {
	pool    *pgxpool.Pool
	timeout time.Duration
	logger  *slog.Logger

	up *prometheus.Desc
}

// New returns a Collector. It does not touch the database.
func New(pool *pgxpool.Pool, timeout time.Duration, logger *slog.Logger) *Collector {
	return &Collector{
		pool:    pool,
		timeout: timeout,
		logger:  logger,
		up: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "up"), // "pg_up"
			"Whether the last scrape could reach PostgreSQL (1 = yes, 0 = no).",
			nil, // variable labels: none
			nil, // constant labels: none
		),
	}
}

// Describe sends every Desc this Collector can produce. The registry
// calls it once, at registration, to check for duplicate metric names.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.up
}

// Collect runs on every scrape of /metrics. It queries the database and
// sends one Metric per value.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()

	up := 1.0
	if err := c.pool.Ping(ctx); err != nil {
		c.logger.Error("cannot reach PostgreSQL", "err", err)
		up = 0
	}
	ch <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, up)
}
