package advisor

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// bounds is a small latency histogram: ≤10 ms, ≤100 ms, ≤1 s, more.
var bounds = []float64{0.01, 0.1, 1, math.Inf(1)}

// snap returns a snapshot with settings that raise no findings, holding qs.
func snap(qs ...collector.QuerySnapshot) collector.Snapshot {
	s := collector.Snapshot{
		Version: "2.4.1",
		Settings: collector.BucketConfig{Duration: time.Minute, MaxBuckets: 10,
			PlanCapture: true, NormalizedQuery: true},
		Bounds:          bounds,
		Tracked:         len(qs),
		Queries:         qs,
		ErrorsBySQLCode: map[string]int64{},
	}
	for _, q := range qs {
		s.TotalCalls += q.Calls
		s.TotalExecTimeMillis += q.ExecTimeMillis
	}
	return s
}

// q returns a query snapshot with calls, mean ms and no other signal.
func q(id int64, calls int64, meanMs float64) collector.QuerySnapshot {
	return collector.QuerySnapshot{
		QueryStat: collector.QueryStat{Datname: "app", Username: "web", QueryID: id,
			Calls: calls, ExecTimeMillis: float64(calls) * meanMs},
		Errors: map[string]int64{},
	}
}

type fakePlans map[int64]string

func (f fakePlans) Get(_ context.Context, id int64) (collector.QueryInfo, bool, error) {
	p, ok := f[id]
	if !ok {
		return collector.QueryInfo{}, false, errors.New("not found")
	}
	return collector.QueryInfo{QueryID: id, Plan: p}, false, nil
}

// advisors returns "advisor/queryid" for each finding, in order.
func advisors(fs []Finding) string {
	var out []string
	for _, f := range fs {
		s := f.Advisor
		if f.QueryID != "" {
			s += "/" + f.QueryID
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestAdvise(t *testing.T) {
	with := func(s collector.Snapshot, f func(*collector.Snapshot)) collector.Snapshot { f(&s); return s }
	mod := func(x collector.QuerySnapshot, f func(*collector.QuerySnapshot)) collector.QuerySnapshot {
		f(&x)
		return x
	}

	tests := []struct {
		name  string
		s     collector.Snapshot
		plans fakePlans
		want  string
	}{
		{"healthy", snap(q(1, 1000, 1), q(2, 1000, 1)), nil, ""},
		{"no data", collector.Snapshot{}, nil, "exporter.no_data"},
		{"settings", with(snap(), func(s *collector.Snapshot) {
			s.Settings.PlanCapture, s.Settings.NormalizedQuery, s.MissedBuckets = false, false, 3
		}), nil, "exporter.missed_buckets settings.normalized_query settings.plan_capture"},

		{"dominant", snap(q(1, 100, 1000), q(2, 100, 10)), nil, "query.dominant/1"},
		{"dominant needs a minute of total time", snap(q(1, 10, 1000), q(2, 10, 10)), nil, ""},
		{"dominant needs two queries", snap(q(1, 100, 1000)), nil, ""},

		{"cache misses", snap(mod(q(1, 10, 1), func(x *collector.QuerySnapshot) {
			x.SharedBlksHit, x.SharedBlksRead = 30_000, 10_000
		})), nil, "query.cache_misses/1"},
		{"cache misses below share", snap(mod(q(1, 10, 1), func(x *collector.QuerySnapshot) {
			x.SharedBlksHit, x.SharedBlksRead = 50_000, 10_000
		})), nil, ""},
		{"cache misses below blocks", snap(mod(q(1, 10, 1), func(x *collector.QuerySnapshot) {
			x.SharedBlksHit, x.SharedBlksRead = 0, 9_999
		})), nil, ""},

		// 200 calls, mean 10 ms; 2 calls (1%) between 100 ms and 1 s, so
		// p99 ≤ 1 s: 100 × the mean.
		{"slow tail", snap(mod(q(1, 200, 10), func(x *collector.QuerySnapshot) {
			x.Resp = []int64{190, 8, 2, 0}
		})), nil, "query.slow_tail/1"},
		{"slow tail p99 in the fast range", snap(mod(q(1, 200, 10), func(x *collector.QuerySnapshot) {
			x.Resp = []int64{199, 1, 0, 0}
		})), nil, ""},
		{"slow tail needs calls", snap(mod(q(1, 99, 10), func(x *collector.QuerySnapshot) {
			x.Resp = []int64{90, 7, 2, 0}
		})), nil, ""},

		{"errors, all failing", snap(mod(q(1, 10, 1), func(x *collector.QuerySnapshot) {
			x.Errors = map[string]int64{"22012": 10}
		})), nil, "query.errors/1"},
		{"errors", snap(mod(q(1, 990, 1), func(x *collector.QuerySnapshot) {
			x.Errors = map[string]int64{"40P01": 6, "57014": 4}
		})), nil, "query.errors/1"},
		{"errors at share", snap(mod(q(1, 1000, 1), func(x *collector.QuerySnapshot) {
			x.Errors = map[string]int64{"40P01": 10}
		})), nil, "query.errors/1"},
		{"errors below share", snap(mod(q(1, 1001, 1), func(x *collector.QuerySnapshot) {
			x.Errors = map[string]int64{"40P01": 10}
		})), nil, ""},
		{"errors below count", snap(mod(q(1, 10, 1), func(x *collector.QuerySnapshot) {
			x.Errors = map[string]int64{"40P01": 9}
		})), nil, ""},

		{"plan changes", snap(mod(q(1, 10, 1), func(x *collector.QuerySnapshot) { x.PlanChanges = 3 })), nil, "query.plan_unstable/1"},
		{"plan shapes", snap(mod(q(1, 10, 1), func(x *collector.QuerySnapshot) { x.PlanShapes = 3 })), nil, "query.plan_unstable/1"},
		{"plans stable", snap(mod(q(1, 10, 1), func(x *collector.QuerySnapshot) { x.PlanChanges, x.PlanShapes = 2, 2 })), nil, ""},

		{"seq scan", snap(q(1, 100, 20)), fakePlans{1: "Seq Scan on orders\n  Filter: (customer_id = 42)"}, "query.seq_scan/1"},
		{"seq scan without filter", snap(q(1, 100, 20)), fakePlans{1: "Seq Scan on orders"}, ""},
		{"seq scan on a fast query", snap(q(1, 100, 1)), fakePlans{1: "Seq Scan on orders\n  Filter: (customer_id = 42)"}, ""},
		{"seq scan without plan capture", with(snap(q(1, 100, 20)), func(s *collector.Snapshot) { s.Settings.PlanCapture = false }),
			fakePlans{1: "Seq Scan on orders\n  Filter: (customer_id = 42)"}, "settings.plan_capture"},
		{"seq scan, plan not found", snap(q(1, 100, 20)), fakePlans{}, ""},

		{"warnings before info, then by advisor", with(snap(
			mod(q(1, 100, 1000), func(x *collector.QuerySnapshot) { x.PlanChanges = 5 }),
			mod(q(2, 100, 10), func(x *collector.QuerySnapshot) { x.SharedBlksRead = 20_000 }),
		), func(s *collector.Snapshot) { s.Settings.NormalizedQuery = false }), nil,
			"query.cache_misses/2 query.plan_unstable/1 query.dominant/1 settings.normalized_query"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var plans PlanSource
			if tt.plans != nil {
				plans = tt.plans
			}
			if got := advisors(Advise(context.Background(), tt.s, plans)); got != tt.want {
				t.Errorf("findings = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestFindingText pins the wording of findings whose evidence is computed.
func TestFindingText(t *testing.T) {
	ctx := context.Background()
	s := snap(collector.QuerySnapshot{
		QueryStat: collector.QueryStat{Datname: "app", Username: "web", QueryID: -42,
			Calls: 200, ExecTimeMillis: 2000, Resp: []int64{190, 6, 0, 4}},
		Errors: map[string]int64{"57014": 4, "40P01": 6},
	})
	fs := Advise(ctx, s, fakePlans{-42: "Hash Join\n  ->  Seq Scan on public.orders o\n        Filter: ((status)::text = 'open'::text AND total > 100.5)\n  ->  Hash\n        ->  Seq Scan on customers"})
	want := map[string]string{
		"query.errors":    "10 failed executions (5.0%), by SQLSTATE: 40P01 × 6, 57014 × 4.",
		"query.slow_tail": "Mean 10 ms per call, but 1% of 200 calls took over 1.00 s (from pg_stat_monitor's latency histogram).",
		"query.seq_scan":  "Mean 10 ms over 200 calls; its plan reads all of public.orders and keeps rows matching ((status)::text = ?::text AND total > ?).",
	}
	if len(fs) != len(want) {
		t.Fatalf("findings: %s", advisors(fs))
	}
	for _, f := range fs {
		if f.Detail != want[f.Advisor] {
			t.Errorf("%s detail:\n got %s\nwant %s", f.Advisor, f.Detail, want[f.Advisor])
		}
		if f.QueryID != "-42" || f.Datname != "app" || f.Username != "web" {
			t.Errorf("%s: query fields %q %q %q", f.Advisor, f.QueryID, f.Datname, f.Username)
		}
	}
}

func TestPercentile(t *testing.T) {
	tests := []struct {
		resp []int64
		p    float64
		want float64
		open bool
	}{
		{[]int64{100, 0, 0, 0}, 0.99, 0.01, false},
		{[]int64{98, 1, 1, 0}, 0.99, 0.1, false}, // the 99th of 100 calls is in ≤100 ms
		{[]int64{98, 0, 1, 1}, 0.99, 1, false},   // ... in ≤1 s
		{[]int64{0, 0, 0, 5}, 0.99, 1, true},     // open-ended: more than 1 s
		{[]int64{0, 0, 0, 0}, 0.99, 0, false},    // no calls
		{[]int64{1, 2}, 0.99, 0, false},          // other histogram settings
		{nil, 0.99, 0, false},
	}
	for _, tt := range tests {
		got, open := percentile(tt.resp, bounds, tt.p)
		if got != tt.want || open != tt.open {
			t.Errorf("percentile(%v, %v) = %v, %v; want %v, %v", tt.resp, tt.p, got, open, tt.want, tt.open)
		}
	}
}

func TestFilteredSeqScans(t *testing.T) {
	plan := `Nested Loop
  ->  Seq Scan on a
        Filter: (x = 1)
  ->  Seq Scan on b
  ->  Index Scan using c_pkey on c
        Filter: (y = 'z'::text)
  ->  Seq Scan on d
        ->  Seq Scan on e
              Filter: (z IS NULL)`
	got := filteredSeqScans(plan)
	want := []scanFilter{{"a", "(x = ?)"}, {"e", "(z IS NULL)"}}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}
