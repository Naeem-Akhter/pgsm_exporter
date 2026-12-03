package otlp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// TestStart pushes a registry with a counter and a histogram to a fake
// OTLP/HTTP receiver and checks both arrive, with the histogram's
// bounds and the service resource.
func TestStart(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{} // metric name -> data type
	var service string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req colmetrics.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			t.Errorf("decode OTLP request: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, rm := range req.ResourceMetrics {
			for _, a := range rm.Resource.Attributes {
				if a.Key == "service.name" {
					service = a.Value.GetStringValue()
				}
			}
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					switch {
					case m.GetSum() != nil:
						got[m.Name] = "sum"
					case m.GetHistogram() != nil:
						got[m.Name] = "histogram"
						if b := m.GetHistogram().DataPoints[0].ExplicitBounds; len(b) != 2 {
							t.Errorf("histogram bounds %v, want 2", b)
						}
					}
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	reg := prometheus.NewRegistry()
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: "test_calls_total", Help: "Calls."})
	h := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "test_latency_seconds", Help: "Latency.", Buckets: []float64{0.1, 1}})
	reg.MustRegister(c, h)
	c.Add(3)
	h.Observe(0.5)

	shutdown, err := Start(context.Background(), Config{Endpoint: srv.URL + "/v1/metrics", Interval: time.Hour, Version: "test"}, reg)
	if err != nil {
		t.Fatal(err)
	}
	// The interval is an hour: only the final push on shutdown sends.
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got["test_calls_total"] != "sum" || got["test_latency_seconds"] != "histogram" || service != "pgsm_exporter" {
		t.Errorf("received %v from service %q; want a sum, a histogram and service pgsm_exporter", got, service)
	}
}
