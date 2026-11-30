package collector

import (
	"context"
	"errors"
	"io"
	"log/slog"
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

var (
	quietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	testConfig  = Config{TopN: 10, IdleTimeout: time.Hour, ScrapeTimeout: time.Second}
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
