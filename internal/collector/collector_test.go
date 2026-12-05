package collector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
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
	// errBatches are returned by successive CompletedErrors calls (nil
	// once used up); errRanges records their (after, upTo) arguments.
	errBatches [][]ErrorStat
	errRanges  [][2]time.Time
	errsErr    error
	// planBatches are returned by successive CompletedPlans calls (nil
	// once used up).
	planBatches [][]PlanStat
	planCapture bool
	// wlBatches are returned by successive CompletedWorkload calls (nil
	// once used up).
	wlBatches [][]WorkloadStat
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
	cfg := BucketConfig{Duration: time.Minute, MaxBuckets: 10, PlanCapture: f.planCapture}
	if len(f.nows) > 0 {
		cfg.Now = f.nows[0]
		if len(f.nows) > 1 {
			f.nows = f.nows[1:]
		}
	}
	return cfg, f.settingsErr
}
func (f *fakeSource) CompletedErrors(_ context.Context, after, upTo time.Time) ([]ErrorStat, error) {
	f.errRanges = append(f.errRanges, [2]time.Time{after, upTo})
	if f.errsErr != nil {
		return nil, f.errsErr
	}
	if len(f.errBatches) == 0 {
		return nil, nil
	}
	next := f.errBatches[0]
	f.errBatches = f.errBatches[1:]
	return next, nil
}
func (f *fakeSource) CompletedPlans(context.Context, time.Time, time.Time) ([]PlanStat, error) {
	if len(f.planBatches) == 0 {
		return nil, nil
	}
	next := f.planBatches[0]
	f.planBatches = f.planBatches[1:]
	return next, nil
}
func (f *fakeSource) CompletedWorkload(context.Context, time.Time, time.Time) ([]WorkloadStat, error) {
	if len(f.wlBatches) == 0 {
		return nil, nil
	}
	next := f.wlBatches[0]
	f.wlBatches = f.wlBatches[1:]
	return next, nil
}
func (f *fakeSource) HistogramBounds(context.Context) ([]float64, error) {
	return []float64{0.001, 0.01, math.Inf(1)}, nil
}

var (
	quietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	testConfig  = Config{TopN: 10, HistogramTopN: 10, ErrorsTopN: 10, IdleTimeout: time.Hour, ScrapeTimeout: time.Second}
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

// TestErrors checks per-query error counters add up across scrapes, are
// cut to ErrorsTopN, and that the all-queries total by SQLSTATE is not.
func TestErrors(t *testing.T) {
	src := &fakeSource{
		version: "2.4.1",
		batches: [][]QueryStat{
			{{QueryID: 7, LastBucket: at(1), Calls: 3}, {QueryID: 8, LastBucket: at(1), Calls: 1}},
			{{QueryID: 7, LastBucket: at(2), Calls: 2}},
		},
		errBatches: [][]ErrorStat{
			{
				{QueryID: 7, SQLCode: "22012", LastBucket: at(1), Count: 3},
				{QueryID: 8, SQLCode: "42P01", LastBucket: at(1), Count: 1},
			},
			{{QueryID: 7, SQLCode: "22012", LastBucket: at(2), Count: 2}},
		},
	}
	cfg := testConfig
	cfg.ErrorsTopN = 1
	c := New(src, cfg, quietLogger)

	want := `
# HELP pg_stat_monitor_errors_total Executions of any query that failed with ERROR or worse, by SQLSTATE, since the exporter started.
# TYPE pg_stat_monitor_errors_total counter
pg_stat_monitor_errors_total{sqlcode="22012"} 5
pg_stat_monitor_errors_total{sqlcode="42P01"} 1
# HELP pg_stat_monitor_query_errors_total Executions that failed with ERROR or worse, by SQLSTATE since the exporter started tracking the query.
# TYPE pg_stat_monitor_query_errors_total counter
pg_stat_monitor_query_errors_total{datname="",queryid="7",sqlcode="22012",username=""} 5
# HELP pg_stat_monitor_tracked_query_errors (query, SQLSTATE) pairs the exporter holds error counts for (before the top-N cut).
# TYPE pg_stat_monitor_tracked_query_errors gauge
pg_stat_monitor_tracked_query_errors 2
`
	testutil.CollectAndCount(c) // scrape 1
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), metricNames(want)...); err != nil {
		t.Error(err)
	}
	// The error reads covered exactly the buckets the stats reads did.
	wantRanges := [][2]time.Time{{{}, at(1)}, {at(1), at(2)}}
	if !slices.Equal(src.errRanges, wantRanges) {
		t.Errorf("CompletedErrors ranges = %v, want %v", src.errRanges, wantRanges)
	}
}

// TestErrorsReadFailure checks a failed error read adds nothing, so the
// next scrape reads the same buckets again and nothing is counted twice.
func TestErrorsReadFailure(t *testing.T) {
	src := &fakeSource{
		version: "2.4.1",
		batches: [][]QueryStat{{{QueryID: 7, LastBucket: at(1), Calls: 3}}},
		errsErr: errors.New("boom"),
	}
	c := New(src, testConfig, quietLogger)
	testutil.CollectAndCount(c)
	if n := len(c.totals.byQuery); n != 0 || !c.totals.lastBucket.IsZero() {
		t.Errorf("after a failed error read: %d queries, lastBucket %v; want none", n, c.totals.lastBucket)
	}
	if got := testutil.ToFloat64(c.scrapeErrors.WithLabelValues(stageBuckets)); got != 1 {
		t.Errorf("buckets errors = %v, want 1", got)
	}
}

// TestPlanChanges checks plan changes are counted per bucket across
// scrapes, ignoring constants, and only exported for tracked plans.
func TestPlanChanges(t *testing.T) {
	const (
		index = "Index Scan using t_pkey on t\n  Index Cond: (id = %d)"
		seq   = "Seq Scan on t\n  Filter: (id = %d)"
	)
	src := &fakeSource{
		version:     "2.4.1",
		planCapture: true,
		batches: [][]QueryStat{
			{{QueryID: 1, LastBucket: at(2), Calls: 3}, {QueryID: 2, LastBucket: at(2), Calls: 1}},
			{{QueryID: 1, LastBucket: at(3), Calls: 3}},
		},
		planBatches: [][]PlanStat{
			{
				// Same plan, different constants: one shape, no change.
				{QueryID: 1, Bucket: at(1), Plan: fmt.Sprintf(index, 42), Calls: 1},
				{QueryID: 1, Bucket: at(1), Plan: fmt.Sprintf(index, 43), Calls: 1},
				// The seq scan wins bucket 2: one change.
				{QueryID: 1, Bucket: at(2), Plan: fmt.Sprintf(seq, 44), Calls: 2},
				{QueryID: 1, Bucket: at(2), Plan: fmt.Sprintf(index, 45), Calls: 1},
			},
			// Back to the index scan in the next scrape: a second change.
			{{QueryID: 1, Bucket: at(3), Plan: fmt.Sprintf(index, 46), Calls: 3}},
		},
	}
	c := New(src, testConfig, quietLogger)

	want := `
# HELP pg_stat_monitor_query_plan_capture_enabled Whether pg_stat_monitor captures query plans (pgsm_enable_query_plan); plan metrics need it.
# TYPE pg_stat_monitor_query_plan_capture_enabled gauge
pg_stat_monitor_query_plan_capture_enabled 1
# HELP pg_stat_monitor_query_plan_changes_total Times the plan a query used most in a bucket differed from the bucket before since the exporter started tracking the query.
# TYPE pg_stat_monitor_query_plan_changes_total counter
pg_stat_monitor_query_plan_changes_total{datname="",queryid="1",username=""} 2
# HELP pg_stat_monitor_query_plans Distinct plans seen for the query, ignoring constants (at most 64) since the exporter started tracking the query.
# TYPE pg_stat_monitor_query_plans gauge
pg_stat_monitor_query_plans{datname="",queryid="1",username=""} 2
`
	testutil.CollectAndCount(c) // scrape 1
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), metricNames(want)...); err != nil {
		t.Error(err)
	}
}

// TestWorkload checks load is grouped by application name and a
// sqlcommenter key, adds up across scrapes, and that groups beyond the
// limit go to "__other__". Latency histograms add up range by range, and a
// group without one (a row from before the histogram was read) has none.
func TestWorkload(t *testing.T) {
	src := &fakeSource{
		version: "2.4.1",
		batches: [][]QueryStat{
			{{QueryID: 1, LastBucket: at(1), Calls: 1}},
			{{QueryID: 1, LastBucket: at(2), Calls: 1}},
		},
		wlBatches: [][]WorkloadStat{
			{
				{Datname: "app", ApplicationName: "api", Comments: "/*route='%2Forders',db_driver='pgx'*/", LastBucket: at(1), Calls: 3, ExecTimeMillis: 300, Rows: 3, Resp: []int64{0, 2, 1}},
				{Datname: "app", ApplicationName: "api", Comments: "/*route='%2Fusers'*/", LastBucket: at(1), Calls: 1, ExecTimeMillis: 100, Rows: 1},
			},
			{
				{Datname: "app", ApplicationName: "api", Comments: "/*route='%2Forders'*/", LastBucket: at(2), Calls: 2, ExecTimeMillis: 200, Rows: 2, Resp: []int64{1, 1, 0}},
				// A third group: over the limit of 2, so it goes to __other__.
				{Datname: "app", ApplicationName: "batch", LastBucket: at(2), Calls: 5, ExecTimeMillis: 5000, Rows: 50, Resp: []int64{0, 0, 5}},
			},
		},
	}
	cfg := testConfig
	var err error
	if cfg.GroupBy, err = ParseGroupBy("application_name, comment.route"); err != nil {
		t.Fatal(err)
	}
	cfg.GroupLimit = 2
	c := New(src, cfg, quietLogger)

	want := `
# HELP pg_stat_monitor_tracked_workload_groups Workload groups with a series of their own (at most --pgsm.group-by-limit).
# TYPE pg_stat_monitor_tracked_workload_groups gauge
pg_stat_monitor_tracked_workload_groups 2
# HELP pg_stat_monitor_workload_calls_total Executions of all queries by database and --pgsm.group-by fields, since the exporter started.
# TYPE pg_stat_monitor_workload_calls_total counter
pg_stat_monitor_workload_calls_total{application_name="__other__",datname="app",route="__other__"} 5
pg_stat_monitor_workload_calls_total{application_name="api",datname="app",route="/orders"} 5
pg_stat_monitor_workload_calls_total{application_name="api",datname="app",route="/users"} 1
# HELP pg_stat_monitor_workload_exec_time_seconds_total Execution time of all queries by database and --pgsm.group-by fields, since the exporter started.
# TYPE pg_stat_monitor_workload_exec_time_seconds_total counter
pg_stat_monitor_workload_exec_time_seconds_total{application_name="__other__",datname="app",route="__other__"} 5
pg_stat_monitor_workload_exec_time_seconds_total{application_name="api",datname="app",route="/orders"} 0.5
pg_stat_monitor_workload_exec_time_seconds_total{application_name="api",datname="app",route="/users"} 0.1
# HELP pg_stat_monitor_workload_latency_seconds Execution time per call of all queries, as pg_stat_monitor's histogram, by database and --pgsm.group-by fields, since the exporter started.
# TYPE pg_stat_monitor_workload_latency_seconds histogram
pg_stat_monitor_workload_latency_seconds_bucket{application_name="__other__",datname="app",route="__other__",le="0.001"} 0
pg_stat_monitor_workload_latency_seconds_bucket{application_name="__other__",datname="app",route="__other__",le="0.01"} 0
pg_stat_monitor_workload_latency_seconds_bucket{application_name="__other__",datname="app",route="__other__",le="+Inf"} 5
pg_stat_monitor_workload_latency_seconds_sum{application_name="__other__",datname="app",route="__other__"} 5
pg_stat_monitor_workload_latency_seconds_count{application_name="__other__",datname="app",route="__other__"} 5
pg_stat_monitor_workload_latency_seconds_bucket{application_name="api",datname="app",route="/orders",le="0.001"} 1
pg_stat_monitor_workload_latency_seconds_bucket{application_name="api",datname="app",route="/orders",le="0.01"} 4
pg_stat_monitor_workload_latency_seconds_bucket{application_name="api",datname="app",route="/orders",le="+Inf"} 5
pg_stat_monitor_workload_latency_seconds_sum{application_name="api",datname="app",route="/orders"} 0.5
pg_stat_monitor_workload_latency_seconds_count{application_name="api",datname="app",route="/orders"} 5
`
	testutil.CollectAndCount(c) // scrape 1
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), metricNames(want)...); err != nil {
		t.Error(err)
	}
}

// TestWorkloadDisabled checks no workload metrics or SQL without GroupBy.
func TestWorkloadDisabled(t *testing.T) {
	src := &fakeSource{
		version:   "2.4.1",
		batches:   [][]QueryStat{{{QueryID: 1, LastBucket: at(1), Calls: 1}}},
		wlBatches: [][]WorkloadStat{{{Datname: "app", Calls: 1, LastBucket: at(1)}}},
	}
	c := New(src, testConfig, quietLogger)
	if n := testutil.CollectAndCount(c, "pg_stat_monitor_workload_calls_total"); n != 0 {
		t.Errorf("got %d workload series, want 0", n)
	}
	if len(src.wlBatches) != 1 {
		t.Error("CompletedWorkload was called without --pgsm.group-by")
	}
}
