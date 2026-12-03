// Package otlp pushes the exporter's metrics to an OpenTelemetry
// collector or backend over OTLP/HTTP, next to the Prometheus /metrics
// endpoint. It reads the same registry through the OpenTelemetry
// Prometheus bridge, so the metrics are identical; latency histograms
// arrive as OTLP histograms with the same bounds.
package otlp

import (
	"context"
	"time"

	prombridge "go.opentelemetry.io/contrib/bridges/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/prometheus/client_golang/prometheus"
)

// Config selects where and how often to push.
type Config struct {
	// Endpoint is the full OTLP/HTTP metrics URL, e.g.
	// http://otel-collector:4318/v1/metrics. Headers, TLS and timeouts
	// follow the standard OTEL_EXPORTER_OTLP_* environment variables.
	Endpoint string
	Interval time.Duration
	Version  string // service.version
}

// Start pushes everything gather collects every cfg.Interval until the
// returned shutdown function is called, which pushes once more.
func Start(ctx context.Context, cfg Config, gather prometheus.Gatherer) (shutdown func(context.Context) error, err error) {
	exp, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(cfg.Endpoint))
	if err != nil {
		return nil, err
	}
	// Schemaless, so the merge with the SDK's default resource cannot
	// conflict over semantic-convention versions.
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(
		attribute.String("service.name", "pgsm_exporter"),
		attribute.String("service.version", cfg.Version),
		attribute.String("db.system", "postgresql"),
	))
	if err != nil {
		return nil, err
	}
	reader := sdkmetric.NewPeriodicReader(exp,
		sdkmetric.WithInterval(cfg.Interval),
		sdkmetric.WithProducer(prombridge.NewMetricProducer(prombridge.WithGatherer(gather))),
	)
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithResource(res))
	return mp.Shutdown, nil
}
