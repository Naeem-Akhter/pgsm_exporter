package module

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeStatements struct {
	loaded, installed bool
	reads             [][]StatementStat // one per Statements call; the last repeats
	infos             []StatementsInfo  // likewise for Info
}

func (f *fakeStatements) Loaded(context.Context) (bool, bool, error) {
	return f.loaded, f.installed, nil
}
func (f *fakeStatements) Statements(context.Context) ([]StatementStat, error) {
	r := f.reads[0]
	if len(f.reads) > 1 {
		f.reads = f.reads[1:]
	}
	return r, nil
}
func (f *fakeStatements) Info(context.Context) (StatementsInfo, error) {
	i := f.infos[0]
	if len(f.infos) > 1 {
		f.infos = f.infos[1:]
	}
	return i, nil
}

func TestStatementsDetect(t *testing.T) {
	for _, tt := range []struct {
		name              string
		loaded, installed bool
		ok                bool
	}{
		{"not preloaded", false, true, false},
		{"not created", true, false, false},
		{"ready", true, true, true},
	} {
		ok, reason, err := NewStatements(&fakeStatements{loaded: tt.loaded, installed: tt.installed}, 1).Detect(context.Background())
		if err != nil || ok != tt.ok || (!ok && reason == "") {
			t.Errorf("%s: ok %v, reason %q, err %v; want ok %v", tt.name, ok, reason, err, tt.ok)
		}
	}
}

// TestStatements scrapes four times: the first read primes; the second
// adds increases; the third sees query 2 evicted and back with lower
// counts (all new); the fourth follows a full reset.
func TestStatements(t *testing.T) {
	t0 := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	reset2 := t0.Add(time.Hour)
	src := &fakeStatements{
		loaded: true, installed: true,
		reads: [][]StatementStat{
			{
				{Datname: "app", Username: "u", QueryID: 1, Calls: 100, ExecTimeMillis: 10000}, // history
				{Datname: "app", Username: "u", QueryID: 2, Calls: 50, ExecTimeMillis: 500},
			},
			{
				{Datname: "app", Username: "u", QueryID: 1, Calls: 110, ExecTimeMillis: 11000, Rows: 10},
				{Datname: "app", Username: "u", QueryID: 2, Calls: 60, ExecTimeMillis: 600},
			},
			{
				{Datname: "app", Username: "u", QueryID: 1, Calls: 110, ExecTimeMillis: 11000, Rows: 10}, // idle
				{Datname: "app", Username: "u", QueryID: 2, Calls: 3, ExecTimeMillis: 30},                // evicted, back
			},
			{
				{Datname: "app", Username: "u", QueryID: 1, Calls: 5, ExecTimeMillis: 500, Rows: 5}, // after reset
			},
		},
		infos: []StatementsInfo{{StatsReset: t0}, {StatsReset: t0}, {Dealloc: 1, StatsReset: t0}, {Dealloc: 0, StatsReset: reset2}},
	}
	s := NewStatements(src, 10)
	c := collectModule{s}
	for range 3 {
		testutil.CollectAndCount(c)
	}

	want := `
# HELP pg_stat_statements_dealloc Entries pg_stat_statements evicted because pg_stat_statements.max was reached, since its last reset; rising means max is too small.
# TYPE pg_stat_statements_dealloc gauge
pg_stat_statements_dealloc 0
# HELP pg_stat_statements_query_calls_total Number of executions since the exporter started tracking the query.
# TYPE pg_stat_statements_query_calls_total counter
pg_stat_statements_query_calls_total{datname="app",queryid="1",username="u"} 15
pg_stat_statements_query_calls_total{datname="app",queryid="2",username="u"} 13
# HELP pg_stat_statements_query_exec_time_seconds_total Total execution time since the exporter started tracking the query.
# TYPE pg_stat_statements_query_exec_time_seconds_total counter
pg_stat_statements_query_exec_time_seconds_total{datname="app",queryid="1",username="u"} 1.5
pg_stat_statements_query_exec_time_seconds_total{datname="app",queryid="2",username="u"} 0.13
# HELP pg_stat_statements_query_rows_total Rows returned or affected since the exporter started tracking the query.
# TYPE pg_stat_statements_query_rows_total counter
pg_stat_statements_query_rows_total{datname="app",queryid="1",username="u"} 15
pg_stat_statements_query_rows_total{datname="app",queryid="2",username="u"} 0
`
	names := []string{"pg_stat_statements_dealloc", "pg_stat_statements_query_calls_total",
		"pg_stat_statements_query_exec_time_seconds_total", "pg_stat_statements_query_rows_total"}
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), names...); err != nil {
		t.Error(err)
	}
}

func TestStatementsEvictsIdle(t *testing.T) {
	now := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	s := NewStatements(nil, 10)
	s.now = func() time.Time { return now }
	s.add([]StatementStat{{QueryID: 1, Calls: 1}}, now)
	s.add([]StatementStat{{QueryID: 1, Calls: 2}}, now)
	if len(s.totals) != 1 {
		t.Fatalf("totals = %v, want query 1", s.totals)
	}
	now = now.Add(2 * time.Hour)
	s.add([]StatementStat{{QueryID: 1, Calls: 2}}, now.Add(-2*time.Hour))
	if len(s.totals) != 0 {
		t.Errorf("after 2h idle: %d queries, want 0", len(s.totals))
	}
}
