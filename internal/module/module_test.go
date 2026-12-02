package module

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// fakeModule answers from fields set by each test.
type fakeModule struct {
	ok         bool
	reason     string
	detectErr  error
	collectErr error
	desc       *prometheus.Desc
	collected  int
}

func (f *fakeModule) Detect(context.Context) (bool, string, error) {
	return f.ok, f.reason, f.detectErr
}
func (f *fakeModule) Describe(ch chan<- *prometheus.Desc) { ch <- f.desc }
func (f *fakeModule) Collect(_ context.Context, ch chan<- prometheus.Metric) error {
	f.collected++
	ch <- prometheus.MustNewConstMetric(f.desc, prometheus.GaugeValue, 1)
	return f.collectErr
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func newFake(name string) *fakeModule {
	return &fakeModule{ok: true, desc: prometheus.NewDesc("fake_"+name, "Fake.", nil, nil)}
}

func TestCollector(t *testing.T) {
	up, missing, broken, off := newFake("up"), newFake("missing"), newFake("broken"), newFake("off")
	missing.ok, missing.reason = false, "extension pg_wait_sampling is not installed"
	broken.collectErr = errors.New("boom")
	entries := []Entry{
		{Name: "broken", New: func(Deps) Module { return broken }},
		{Name: "missing", New: func(Deps) Module { return missing }},
		{Name: "off", New: func(Deps) Module { return off }},
		{Name: "up", New: func(Deps) Module { return up }},
	}
	c := newCollector(entries, map[string]bool{"broken": true, "missing": true, "up": true},
		Deps{Logger: quiet}, time.Second)

	want := `
# HELP fake_up Fake.
# TYPE fake_up gauge
fake_up 1
# HELP pgsm_exporter_module_available Whether an enabled module can run against the connected database; see the exporter log for why not.
# TYPE pgsm_exporter_module_available gauge
pgsm_exporter_module_available{module="broken"} 1
pgsm_exporter_module_available{module="missing"} 0
pgsm_exporter_module_available{module="up"} 1
# HELP pgsm_exporter_module_enabled Whether the module is switched on with --collector.<module> (1) or not (0).
# TYPE pgsm_exporter_module_enabled gauge
pgsm_exporter_module_enabled{module="broken"} 1
pgsm_exporter_module_enabled{module="missing"} 1
pgsm_exporter_module_enabled{module="off"} 0
pgsm_exporter_module_enabled{module="up"} 1
# HELP pgsm_exporter_module_scrape_errors_total Failed module scrapes, by module.
# TYPE pgsm_exporter_module_scrape_errors_total counter
pgsm_exporter_module_scrape_errors_total{module="broken"} 1
pgsm_exporter_module_scrape_errors_total{module="missing"} 0
pgsm_exporter_module_scrape_errors_total{module="up"} 0
`
	names := []string{"fake_up", "pgsm_exporter_module_available", "pgsm_exporter_module_enabled", "pgsm_exporter_module_scrape_errors_total"}
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), names...); err != nil {
		t.Error(err)
	}
	if missing.collected != 0 || off.collected != 0 {
		t.Errorf("unavailable or disabled modules collected: missing %d, off %d", missing.collected, off.collected)
	}
	if n := testutil.CollectAndCount(c, "pgsm_exporter_module_scrape_duration_seconds"); n != 3 {
		t.Errorf("%d duration series, want 3 (one per enabled module)", n)
	}
}

// TestDetectError checks a failed detection counts an error and does
// not claim the module is available or unavailable.
func TestDetectError(t *testing.T) {
	m := newFake("m")
	m.detectErr = errors.New("connection refused")
	c := newCollector([]Entry{{Name: "m", New: func(Deps) Module { return m }}},
		map[string]bool{"m": true}, Deps{Logger: quiet}, time.Second)
	if n := testutil.CollectAndCount(c, "pgsm_exporter_module_available"); n != 0 {
		t.Errorf("%d availability samples after a failed detection, want 0", n)
	}
	if got := testutil.ToFloat64(c.errors.WithLabelValues("m")); got != 1 {
		t.Errorf("errors = %v, want 1", got)
	}
}
