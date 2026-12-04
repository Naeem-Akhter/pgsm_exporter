package pgstatmonitorreceiver

import (
	"context"
	"errors"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.opentelemetry.io/collector/scraper/scrapererror"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// fakeSource serves one batch of buckets per call, then nothing new.
type fakeSource struct {
	pingErr error
	version string
	batches [][]collector.QueryStat
	errs    []collector.ErrorStat
	plans   []collector.PlanStat
}

func (f *fakeSource) Ping(context.Context) error                  { return f.pingErr }
func (f *fakeSource) PGSMVersion(context.Context) (string, error) { return f.version, nil }
func (f *fakeSource) CompletedBuckets(context.Context, time.Time) ([]collector.QueryStat, error) {
	if len(f.batches) == 0 {
		return nil, nil
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	return b, nil
}
func (f *fakeSource) CompletedErrors(context.Context, time.Time, time.Time) ([]collector.ErrorStat, error) {
	e := f.errs
	f.errs = nil
	return e, nil
}
func (f *fakeSource) CompletedPlans(context.Context, time.Time, time.Time) ([]collector.PlanStat, error) {
	p := f.plans
	f.plans = nil
	return p, nil
}
func (f *fakeSource) CompletedWorkload(context.Context, time.Time, time.Time) ([]collector.WorkloadStat, error) {
	return nil, nil
}
func (f *fakeSource) BucketConfig(context.Context) (collector.BucketConfig, error) {
	return collector.BucketConfig{Duration: time.Minute, MaxBuckets: 10, PlanCapture: true, Now: minute(2)}, nil
}
func (f *fakeSource) HistogramBounds(context.Context) ([]float64, error) {
	return []float64{0.001, 0.01, math.Inf(1)}, nil
}

func minute(n int) time.Time { return time.Date(2026, 12, 3, 10, n, 0, 0, time.UTC) }

func TestConfig(t *testing.T) {
	ok := func(c *Config) *Config { c.DSN = "postgres://otel@db:5432/postgres"; return c }
	tests := []struct {
		name string
		cfg  *Config
		want string
	}{
		{"default with dsn", ok(createDefaultConfig()), ""},
		{"no dsn", createDefaultConfig(), "dsn must be set"},
		{"bad dsn", func() *Config { c := createDefaultConfig(); c.DSN = "postgres://u:secret@[bad"; return c }(), "dsn is not a valid connection string"},
		{"top_n", func() *Config { c := ok(createDefaultConfig()); c.TopN = 0; return c }(), "top_n must be at least 1"},
		{"histogram_top_n", func() *Config { c := ok(createDefaultConfig()); c.HistogramTopN = 51; return c }(), "histogram_top_n must be between 0 and top_n"},
		{"idle_timeout", func() *Config { c := ok(createDefaultConfig()); c.IdleTimeout = 0; return c }(), "idle_timeout must be positive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tt.want {
				t.Errorf("Validate() = %q, want %q", got, tt.want)
			}
			if strings.Contains(got, "secret") {
				t.Errorf("error leaks the password: %q", got)
			}
		})
	}
}

// TestConfigUnmarshal checks the mapstructure keys users write.
func TestConfigUnmarshal(t *testing.T) {
	cfg := createDefaultConfig()
	cm := confmap.NewFromStringMap(map[string]any{
		"dsn": "postgres://otel@db/postgres", "collection_interval": "15s",
		"top_n": 10, "histogram_top_n": 5, "idle_timeout": "30m", "rank_half_life": "0s",
	})
	if err := cm.Unmarshal(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.DSN != "postgres://otel@db/postgres" || cfg.CollectionInterval != 15*time.Second || cfg.TopN != 10 ||
		cfg.HistogramTopN != 5 || cfg.IdleTimeout != 30*time.Minute || cfg.RankHalfLife != 0 {
		t.Errorf("unmarshalled %+v", cfg)
	}
}

func newTestScraper(t *testing.T, src collector.Source) *pgsmScraper {
	t.Helper()
	cfg := createDefaultConfig()
	cfg.DSN = "postgres://otel@db.example:6432/postgres"
	cfg.HistogramTopN = 1
	s := newScraper(cfg, receivertest.NewNopSettings(typeStr))
	s.newSource = func(*pgxpool.Pool) collector.Source { return src }
	if err := s.start(context.Background(), componenttest.NewNopHost()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.shutdown(context.Background()) })
	return s
}

// points flattens md into "name{attrs} value" lines, sorted.
func points(md pmetric.Metrics) []string {
	var out []string
	attrs := func(m pcommon.Map) string {
		var kv []string
		m.Range(func(k string, v pcommon.Value) bool { kv = append(kv, k+"="+v.AsString()); return true })
		sort.Strings(kv)
		return "{" + strings.Join(kv, ",") + "}"
	}
	rms := md.ResourceMetrics()
	for i := 0; i < rms.Len(); i++ {
		sms := rms.At(i).ScopeMetrics()
		for j := 0; j < sms.Len(); j++ {
			ms := sms.At(j).Metrics()
			for k := 0; k < ms.Len(); k++ {
				m := ms.At(k)
				var dps pmetric.NumberDataPointSlice
				switch m.Type() {
				case pmetric.MetricTypeSum:
					dps = m.Sum().DataPoints()
				case pmetric.MetricTypeGauge:
					dps = m.Gauge().DataPoints()
				case pmetric.MetricTypeHistogram:
					hs := m.Histogram().DataPoints()
					for p := 0; p < hs.Len(); p++ {
						h := hs.At(p)
						out = append(out, m.Name()+attrs(h.Attributes())+" count="+pcommon.NewValueInt(int64(h.Count())).AsString()+
							" sum="+pcommon.NewValueDouble(h.Sum()).AsString()+
							" bounds="+fmtFloats(h.ExplicitBounds().AsRaw())+" buckets="+fmtUints(h.BucketCounts().AsRaw()))
					}
					continue
				}
				for p := 0; p < dps.Len(); p++ {
					dp := dps.At(p)
					v := ""
					if dp.ValueType() == pmetric.NumberDataPointValueTypeDouble {
						v = pcommon.NewValueDouble(dp.DoubleValue()).AsString()
					} else {
						v = pcommon.NewValueInt(dp.IntValue()).AsString()
					}
					out = append(out, m.Name()+attrs(dp.Attributes())+" "+v)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func fmtFloats(fs []float64) string {
	var s []string
	for _, f := range fs {
		s = append(s, pcommon.NewValueDouble(f).AsString())
	}
	return strings.Join(s, ",")
}

func fmtUints(us []uint64) string {
	var s []string
	for _, u := range us {
		s = append(s, pcommon.NewValueInt(int64(u)).AsString())
	}
	return strings.Join(s, ",")
}

func TestScrape(t *testing.T) {
	src := &fakeSource{
		version: "2.4.1",
		batches: [][]collector.QueryStat{
			{
				{Datname: "app", Username: "web", QueryID: -9007199254740993, LastBucket: minute(1), Calls: 3, ExecTimeMillis: 15,
					Rows: 3, SharedBlksHit: 10, SharedBlksRead: 2, Resp: []int64{1, 2, 0}},
				{Datname: "app", Username: "batch", QueryID: 7, LastBucket: minute(1), Calls: 1, ExecTimeMillis: 2, Resp: []int64{0, 1, 0}},
			},
			// The second scrape adds one more completed bucket.
			{{Datname: "app", Username: "web", QueryID: -9007199254740993, LastBucket: minute(2), Calls: 2, ExecTimeMillis: 25,
				Rows: 2, SharedBlksHit: 5, Resp: []int64{0, 1, 1}}},
		},
		errs: []collector.ErrorStat{{Datname: "app", Username: "web", QueryID: -9007199254740993, SQLCode: "57014", LastBucket: minute(1), Count: 1}},
	}
	s := newTestScraper(t, src)

	if _, err := s.scrape(context.Background()); err != nil {
		t.Fatal(err)
	}
	md, err := s.scrape(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	res := md.ResourceMetrics().At(0).Resource().Attributes().AsRaw()
	wantRes := map[string]any{"db.system.name": "postgresql", "server.address": "db.example", "server.port": int64(6432), "pg_stat_monitor.version": "2.4.1"}
	for k, v := range wantRes {
		if res[k] != v {
			t.Errorf("resource %s = %v, want %v", k, res[k], v)
		}
	}

	q := "db.namespace=app,postgresql.query.id=-9007199254740993,postgresql.user=web"
	b := "db.namespace=app,postgresql.query.id=7,postgresql.user=batch"
	want := []string{
		"pg_stat_monitor.missed_buckets{} 0",
		"pg_stat_monitor.tracked_queries{} 2",
		"postgresql.errors{db.response.status_code=57014} 1",
		"postgresql.query.calls{" + b + "} 1",
		"postgresql.query.calls{" + q + "} 5",
		// HistogramTopN is 1: only the top query has a histogram. The
		// open-ended last range is the overflow bucket.
		"postgresql.query.duration{" + q + "} count=5 sum=0.04 bounds=0.001,0.01 buckets=1,3,1",
		"postgresql.query.errors{db.namespace=app,db.response.status_code=57014,postgresql.query.id=-9007199254740993,postgresql.user=web} 1",
		"postgresql.query.exec_time{" + b + "} 0.002",
		"postgresql.query.exec_time{" + q + "} 0.04",
		"postgresql.query.plan_changes{" + b + "} 0",
		"postgresql.query.plan_changes{" + q + "} 0",
		"postgresql.query.rows{" + b + "} 0",
		"postgresql.query.rows{" + q + "} 5",
		"postgresql.query.shared_blocks.hit{" + b + "} 0",
		"postgresql.query.shared_blocks.hit{" + q + "} 15",
		"postgresql.query.shared_blocks.read{" + b + "} 0",
		"postgresql.query.shared_blocks.read{" + q + "} 2",
	}
	sort.Strings(want)
	got := points(md)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("points:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Every sum is cumulative and monotonic, from the receiver's start.
	ms := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics()
	for i := 0; i < ms.Len(); i++ {
		m := ms.At(i)
		if m.Type() == pmetric.MetricTypeSum {
			if !m.Sum().IsMonotonic() || m.Sum().AggregationTemporality() != pmetric.AggregationTemporalityCumulative {
				t.Errorf("%s: not a cumulative monotonic sum", m.Name())
			}
			for p := 0; p < m.Sum().DataPoints().Len(); p++ {
				if m.Sum().DataPoints().At(p).StartTimestamp() != s.started {
					t.Errorf("%s: start timestamp is not the receiver's start", m.Name())
				}
			}
		}
	}
}

func TestScrapeErrors(t *testing.T) {
	t.Run("unreachable", func(t *testing.T) {
		s := newTestScraper(t, &fakeSource{pingErr: errors.New("connection refused")})
		md, err := s.scrape(context.Background())
		if err == nil || !strings.Contains(err.Error(), "connection refused") || md.DataPointCount() != 0 {
			t.Errorf("scrape = %d points, %v; want none and the ping error", md.DataPointCount(), err)
		}
		if scrapererror.IsPartialScrapeError(err) {
			t.Error("unreachable database reported as a partial scrape")
		}
	})
	t.Run("not installed", func(t *testing.T) {
		s := newTestScraper(t, &fakeSource{})
		if _, err := s.scrape(context.Background()); err == nil || !strings.Contains(err.Error(), "not installed") {
			t.Errorf("scrape error = %v, want not installed", err)
		}
	})
}

// TestReceiverLifecycle builds the receiver through its factory, as a
// Collector does, and starts and stops it.
func TestReceiverLifecycle(t *testing.T) {
	f := NewFactory()
	if f.Type().String() != "pgstatmonitor" {
		t.Errorf("type = %s", f.Type())
	}
	cfg := f.CreateDefaultConfig().(*Config)
	cfg.DSN = "postgres://otel@127.0.0.1:1/postgres" // nothing listens: scrapes fail, start must not
	cfg.InitialDelay = time.Hour
	r, err := f.CreateMetrics(context.Background(), receivertest.NewNopSettings(f.Type()), cfg, new(consumertest.MetricsSink))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background(), componenttest.NewNopHost()); err != nil {
		t.Fatal(err)
	}
	if err := r.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}
