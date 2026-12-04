// Package pgstatmonitorreceiver is an OpenTelemetry Collector receiver for
// PostgreSQL's pg_stat_monitor extension. It turns pg_stat_monitor's
// per-bucket statistics into cumulative per-query metrics with the same
// logic as pgsm_exporter: each completed bucket is counted exactly once,
// and the number of queries with series of their own is bounded.
package pgstatmonitorreceiver

import (
	"context"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/collector/scraper"
	"go.opentelemetry.io/collector/scraper/scraperhelper"
)

// typeStr is the receiver's name in Collector configuration.
var typeStr = component.MustNewType("pgstatmonitor")

// NewFactory returns the receiver factory, for an OpenTelemetry Collector
// Builder (ocb) manifest.
func NewFactory() receiver.Factory {
	return receiver.NewFactory(typeStr,
		func() component.Config { return createDefaultConfig() },
		receiver.WithMetrics(createMetrics, component.StabilityLevelAlpha))
}

func createMetrics(_ context.Context, set receiver.Settings, cfg component.Config, next consumer.Metrics) (receiver.Metrics, error) {
	c := cfg.(*Config)
	s := newScraper(c, set)
	sc, err := scraper.NewMetrics(s.scrape, scraper.WithStart(s.start), scraper.WithShutdown(s.shutdown))
	if err != nil {
		return nil, err
	}
	return scraperhelper.NewMetricsController(&c.ControllerConfig, set, next,
		scraperhelper.AddMetricsScraper(typeStr, sc))
}
