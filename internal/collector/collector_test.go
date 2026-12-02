package collector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// fakeSource is a Source whose answers are set by each test. Its methods
// have pointer receivers so CompletedBuckets can record its calls.
type fakeSource struct {
	pingErr error
	version string
	batches [][]QueryStat // returned by successive CompletedBuckets calls
	afters  []time.Time   // the "after" argument of each call
	// nows are the database times returned by successive BucketConfig
	// calls; once used up, the last one repeats.
	nows        []time.Time
	settingsErr error
}

func (f *fakeSource) Ping(context.Context) error                  { return f.pingErr }
func (f *fakeSource) PGSMVersion(context.Context) (string, error) { return f.version, nil }
func (f *fakeSource) CompletedBuckets(_ context.Context, after time.Time) ([]QueryStat, error) {
	f.afters = append(f.afters, after)
	if len(f.batches) == 0 {
		return nil, errors.New("no more batches")
	}
	next := f.batches[0]
	f.batches = f.batches[1:]
	return next, nil
}
func (f *fakeSource) BucketConfig(context.Context) (BucketConfig, error) {
	cfg := BucketConfig{Duration: time.Minute, MaxBuckets: 10}
	if len(f.nows) > 0 {
		cfg.Now = f.nows[0]
		if len(f.nows) > 1 {
			f.nows = f.nows[1:]
		}
	}
	return cfg, f.settingsErr
}
func (f *fakeSource) HistogramBounds(context.Context) ([]float64, error) {
	return []float64{0.001, 0.01, math.Inf(1)}, nil
}

var (
	quietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	testConfig  = Config{TopN: 10, HistogramTopN: 10, IdleTimeout: time.Hour, ScrapeTimeout: time.Second}
)

// TestCollectStatus checks pg_up / pg_stat_monitor_installed. It is
// table-driven: each case is a named input plus the exact Prometheus
// text expected for the metrics named in it.
func TestCollectStatus(t *testing.T) {
	tests := []struct {
		name string
		src  *fakeSource
		want string
	}{
		{
			name: "postgres down",
			src:  &fakeSource{pingErr: errors.New("connection refused")},
			want: `
# HELP pg_up Whether the last scrape could reach PostgreSQL (1 = yes, 0 = no).
# TYPE pg_up gauge
pg_up 0
# HELP pgsm_exporter_scrape_errors_total Scrape errors, by the stage that failed.
# TYPE pgsm_exporter_scrape_errors_total counter
pgsm_exporter_scrape_errors_total{stage="buckets"} 0
pgsm_exporter_scrape_errors_total{stage="ping"} 1
pgsm_exporter_scrape_errors_total{stage="settings"} 0
pgsm_exporter_scrape_errors_total{stage="version"} 0
`,
		},
		{
			name: "extension not installed",
			src:  &fakeSource{},
			want: `
# HELP pg_up Whether the last scrape could reach PostgreSQL (1 = yes, 0 = no).
# TYPE pg_up gauge
pg_up 1
# HELP pg_stat_monitor_installed Whether the pg_stat_monitor extension is installed in the connected database.
# TYPE pg_stat_monitor_installed gauge
pg_stat_monitor_installed 0
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := New(tt.src, testConfig, quietLogger)
			if err := testutil.CollectAndCompare(c, strings.NewReader(tt.want), metricNames(tt.want)...); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestCollectAccumulates scrapes three times: two new buckets, then a
// failed read. Counters must add up, then hold steady on the failure.
func TestCollectAccumulates(t *testing.T) {
	src := &fakeSource{
		version: "2.4.1",
		batches: [][]QueryStat{
			{{Datname: "app", Username: "alice", QueryID: -42, LastBucket: at(1), Calls: 3, ExecTimeMillis: 1500}},
			{{Datname: "app", Username: "alice", QueryID: -42, LastBucket: at(2), Calls: 2, ExecTimeMillis: 500}},
		},
	}
	c := New(src, testConfig, quietLogger)

	want := `
# HELP pg_stat_monitor_query_calls_total Number of executions since the exporter started tracking the query.
# TYPE pg_stat_monitor_query_calls_total counter
pg_stat_monitor_query_calls_total{datname="app",queryid="-42",username="alice"} 5
# HELP pg_stat_monitor_query_exec_time_seconds_total Total execution time since the exporter started tracking the query.
# TYPE pg_stat_monitor_query_exec_time_seconds_total counter
pg_stat_monitor_query_exec_time_seconds_total{datname="app",queryid="-42",username="alice"} 2
`
	testutil.CollectAndCount(c) // scrape 1
	for scrape := 2; scrape <= 3; scrape++ {
		if err := testutil.CollectAndCompare(c, strings.NewReader(want), metricNames(want)...); err != nil {
			t.Errorf("scrape %d: %v", scrape, err)
		}
	}

	// Each scrape must ask only for buckets newer than those already added.
	wantAfters := []time.Time{{}, at(1), at(2)}
	if len(src.afters) != len(wantAfters) {
		t.Fatalf("CompletedBuckets called %d times, want %d", len(src.afters), len(wantAfters))
	}
	for i, got := range src.afters {
		if !got.Equal(wantAfters[i]) {
			t.Errorf("call %d: after = %v, want %v", i+1, got, wantAfters[i])
		}
	}

	// Only the third scrape failed (the fake ran out of batches).
	if got := testutil.ToFloat64(c.scrapeErrors.WithLabelValues(stageBuckets)); got != 1 {
		t.Errorf("buckets errors = %v, want 1", got)
	}
}

// TestScrapeDuration checks the duration gauge is sent even when the
// scrape returns early. Its value varies, so only its presence is checked.
func TestScrapeDuration(t *testing.T) {
	c := New(&fakeSource{pingErr: errors.New("down")}, testConfig, quietLogger)
	if n := testutil.CollectAndCount(c, "pgsm_exporter_last_scrape_duration_seconds"); n != 1 {
		t.Errorf("got %d duration samples, want 1", n)
	}
}

// metricNames returns the names from the "# TYPE <name> ..." lines.
func metricNames(text string) []string {
	var names []string
	for _, line := range strings.Split(text, "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[1] == "TYPE" {
			names = append(names, f[2])
		}
	}
	return names
}

// TestMissedBucketsCounted scrapes three times; the database clock jumps
// 15 minutes between the second and third, as if the exporter had been
// down. With 10 buckets of 60 s, 6 of the 15 completed buckets are gone.
func TestMissedBucketsCounted(t *testing.T) {
	t0 := at(0).Add(30 * time.Second)
	src := &fakeSource{
		version: "2.4.1",
		batches: [][]QueryStat{nil, nil, nil},
		nows:    []time.Time{t0, t0.Add(15 * time.Second), t0.Add(15*time.Second + 15*time.Minute)},
	}
	c := New(src, testConfig, quietLogger)

	want := `
# HELP pg_stat_monitor_bucket_duration_seconds Length of one pg_stat_monitor bucket (pgsm_bucket_time).
# TYPE pg_stat_monitor_bucket_duration_seconds gauge
pg_stat_monitor_bucket_duration_seconds 60
# HELP pg_stat_monitor_max_buckets Number of buckets pg_stat_monitor keeps (pgsm_max_buckets).
# TYPE pg_stat_monitor_max_buckets gauge
pg_stat_monitor_max_buckets 10
# HELP pgsm_exporter_missed_buckets_total pg_stat_monitor buckets overwritten before the exporter read them; their statistics are lost.
# TYPE pgsm_exporter_missed_buckets_total counter
pgsm_exporter_missed_buckets_total %d
`
	for scrape, missed := range []int{0, 0, 6} {
		w := fmt.Sprintf(want, missed)
		if err := testutil.CollectAndCompare(c, strings.NewReader(w), metricNames(w)...); err != nil {
			t.Errorf("scrape %d: %v", scrape+1, err)
		}
	}
}

// TestSettingsErrorSkipsRead checks a failed settings read counts an
// error and does not read buckets, so no bucket is skipped.
func TestSettingsErrorSkipsRead(t *testing.T) {
	src := &fakeSource{version: "2.4.1", settingsErr: errors.New("boom")}
	c := New(src, testConfig, quietLogger)
	testutil.CollectAndCount(c)
	if got := testutil.ToFloat64(c.scrapeErrors.WithLabelValues(stageSettings)); got != 1 {
		t.Errorf("settings errors = %v, want 1", got)
	}
	if len(src.afters) != 0 {
		t.Errorf("CompletedBuckets called %d times, want 0", len(src.afters))
	}
}

// TestLatencyHistogram checks per-range counts become cumulative buckets,
// add up across buckets, and are limited to the top HistogramTopN queries.
func TestLatencyHistogram(t *testing.T) {
	src := &fakeSource{
		version: "2.4.1",
		batches: [][]QueryStat{
			{
				{QueryID: 1, LastBucket: at(1), Calls: 4, ExecTimeMillis: 1000, Resp: []int64{2, 1, 1}},
				{QueryID: 2, LastBucket: at(1), Calls: 1, ExecTimeMillis: 1, Resp: []int64{1, 0, 0}},
			},
			{{QueryID: 1, LastBucket: at(2), Calls: 2, ExecTimeMillis: 500, Resp: []int64{0, 2, 0}}},
		},
	}
	cfg := testConfig
	cfg.HistogramTopN = 1 // query 2 is cheaper, so it gets no histogram
	c := New(src, cfg, quietLogger)

	want := `
# HELP pg_stat_monitor_query_latency_seconds Execution time per call, as pg_stat_monitor's histogram since the exporter started tracking the query.
# TYPE pg_stat_monitor_query_latency_seconds histogram
pg_stat_monitor_query_latency_seconds_bucket{datname="",queryid="1",username="",le="0.001"} 2
pg_stat_monitor_query_latency_seconds_bucket{datname="",queryid="1",username="",le="0.01"} 5
pg_stat_monitor_query_latency_seconds_bucket{datname="",queryid="1",username="",le="+Inf"} 6
pg_stat_monitor_query_latency_seconds_sum{datname="",queryid="1",username=""} 1.5
pg_stat_monitor_query_latency_seconds_count{datname="",queryid="1",username=""} 6
`
	testutil.CollectAndCount(c) // scrape 1
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), "pg_stat_monitor_query_latency_seconds"); err != nil {
		t.Error(err)
	}
}
