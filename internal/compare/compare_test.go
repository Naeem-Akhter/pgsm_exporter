package compare

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

var bounds = []float64{0.001, 0.01, 0.1, math.Inf(1)}

// w builds a window: calls with the given mean latency, all in one
// histogram range, rows per call, and shared block hits and reads.
func w(calls int64, meanMs float64, rng int, rowsPerCall, hit, read int64) collector.WindowStat {
	resp := make([]int64, len(bounds))
	resp[rng] = calls
	return collector.WindowStat{Calls: calls, ExecTimeMillis: float64(calls) * meanMs, Rows: calls * rowsPerCall,
		SharedBlksHit: hit, SharedBlksRead: read, Resp: resp}
}

func TestAnalyze(t *testing.T) {
	changed := time.Date(2026, 12, 5, 14, 2, 0, 0, time.UTC)
	tests := []struct {
		name          string
		row           collector.ComparisonRow
		status, cause string
		ratioOf       string
	}{
		{
			name: "plan change",
			row: collector.ComparisonRow{Before: w(200, 0.5, 0, 1, 1000, 0), After: w(200, 20, 2, 1, 1000, 0),
				PlanBefore: "Index Scan using t_pkey on t", PlanAfter: "Seq Scan on t", PlanChangedAt: changed},
			status: Regressed, ratioOf: "p95",
			cause: `The plan changed at 2026-12-05 14:02 UTC, from "Index Scan using t_pkey on t" to "Seq Scan on t".`,
		},
		{
			name:   "more rows per call",
			row:    collector.ComparisonRow{Before: w(200, 2, 1, 10, 1000, 0), After: w(200, 30, 2, 500, 1000, 0)},
			status: Regressed, ratioOf: "p95",
			cause: "Rows per call rose from 10.0 to 500 with the same plan",
		},
		{
			name:   "cache misses",
			row:    collector.ComparisonRow{Before: w(200, 2, 1, 1, 9900, 100), After: w(200, 30, 2, 1, 4000, 6000)},
			status: Regressed, ratioOf: "p95",
			cause: "Cache hit ratio fell from 99.0% to 40.0%, with 30.0 blocks read from disk per call instead of 0.50",
		},
		{
			name:   "more calls",
			row:    collector.ComparisonRow{Before: w(200, 2, 1, 1, 0, 0), After: w(1000, 30, 2, 1, 0, 0)},
			status: Regressed, ratioOf: "p95",
			cause: "Calls rose 5.0x",
		},
		{
			name:   "unexplained, same histogram range so the mean decides",
			row:    collector.ComparisonRow{Before: w(200, 2, 1, 1, 0, 0), After: w(200, 9, 1, 1, 0, 0), PlanBefore: "Seq Scan on t", PlanAfter: "Seq Scan on t"},
			status: Regressed, ratioOf: "mean",
			cause: "Same plan, rows and cache use",
		},
		{
			name:   "unexplained, plan not captured",
			row:    collector.ComparisonRow{Before: w(200, 2, 1, 1, 0, 0), After: w(200, 9, 1, 1, 0, 0)},
			status: Regressed, ratioOf: "mean",
			cause: "No row or cache change seen, and no captured plan to compare",
		},
		{
			name:   "small change",
			row:    collector.ComparisonRow{Before: w(200, 2, 1, 1, 0, 0), After: w(200, 3, 1, 1, 0, 0)},
			status: Unchanged, ratioOf: "mean",
		},
		{
			name:   "improved",
			row:    collector.ComparisonRow{Before: w(200, 30, 2, 1, 0, 0), After: w(200, 2, 1, 1, 0, 0)},
			status: Improved, ratioOf: "p95",
		},
		{
			name:   "too few calls before",
			row:    collector.ComparisonRow{Before: w(5, 1, 0, 1, 0, 0), After: w(200, 50, 2, 1, 0, 0)},
			status: Unchanged,
		},
		{name: "new", row: collector.ComparisonRow{After: w(200, 1, 0, 1, 0, 0)}, status: New},
		{name: "gone", row: collector.ComparisonRow{Before: w(200, 1, 0, 1, 0, 0)}, status: Gone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.row.QueryID = 7
			r := Analyze(collector.Comparison{Rows: []collector.ComparisonRow{tt.row}, Bounds: bounds, PlanCapture: true},
				Options{All: true})
			if len(r.Queries) != 1 {
				t.Fatalf("queries = %+v", r.Queries)
			}
			q := r.Queries[0]
			if q.Status != tt.status || q.RatioOf != tt.ratioOf || !strings.HasPrefix(q.Cause, tt.cause) {
				t.Errorf("status %q ratio_of %q cause %q;\nwant %q %q %q", q.Status, q.RatioOf, q.Cause, tt.status, tt.ratioOf, tt.cause)
			}
			if tt.cause == "" && q.Cause != "" && q.Status == Regressed {
				t.Errorf("unexpected cause %q", q.Cause)
			}
		})
	}
}

func TestAnalyzeRanking(t *testing.T) {
	rows := []collector.ComparisonRow{
		{QueryID: 1, Before: w(200, 1, 0, 1, 0, 0), After: w(200, 1, 0, 1, 0, 0)},   // unchanged
		{QueryID: 2, Before: w(200, 1, 0, 1, 0, 0), After: w(200, 5, 1, 1, 0, 0)},   // +0.8 s
		{QueryID: 3, Before: w(100, 1, 0, 1, 0, 0), After: w(1000, 50, 2, 1, 0, 0)}, // +49 s
		{QueryID: 4, After: w(500, 1, 0, 1, 0, 0)},                                  // new
		{QueryID: 5, Before: w(200, 50, 2, 1, 0, 0), After: w(200, 1, 0, 1, 0, 0)},  // improved
		{QueryID: 6, Before: w(300, 1, 0, 1, 0, 0), After: w(300, 4, 1, 1, 0, 0)},   // +0.9 s
	}
	r := Analyze(collector.Comparison{Rows: rows, Bounds: bounds, PlanCapture: false}, Options{})
	var ids []string
	for _, q := range r.Queries {
		ids = append(ids, q.QueryID+":"+q.Status)
	}
	if got := strings.Join(ids, " "); got != "3:regressed 6:regressed 2:regressed 4:new 5:improved" {
		t.Errorf("order = %s", got)
	}
	if r.Counts != (Counts{Regressed: 3, New: 1, Improved: 1, Unchanged: 1}) {
		t.Errorf("counts = %+v", r.Counts)
	}
	if len(r.Notes) != 1 || !strings.Contains(r.Notes[0], "pgsm_enable_query_plan") {
		t.Errorf("notes = %v", r.Notes)
	}
	if lim := Analyze(collector.Comparison{Rows: rows, Bounds: bounds}, Options{Limit: 2}); len(lim.Queries) != 2 || lim.Counts.Regressed != 3 {
		t.Errorf("limit 2: %d queries, counts %+v", len(lim.Queries), lim.Counts)
	}
}

func TestMarkdown(t *testing.T) {
	from := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)
	c := collector.Comparison{
		BeforeFrom: from.Add(-24 * time.Hour), BeforeTo: from.Add(-23 * time.Hour), AfterFrom: from, AfterTo: from.Add(time.Hour),
		Bounds: bounds, PlanCapture: true,
		Rows: []collector.ComparisonRow{{QueryID: 3, Datname: "app", Before: w(100, 0.5, 0, 1, 0, 0), After: w(100, 50, 2, 1, 0, 0),
			PlanBefore: "Index Scan using a|b on t", PlanAfter: "Seq Scan on t", PlanChangedAt: from.Add(2 * time.Minute)}},
	}
	got := Analyze(c, Options{}).Markdown()
	for _, want := range []string{
		"## Queries in 2026-12-05 13:00 to 14:00 UTC compared with 2026-12-04 13:00 to 14:00 UTC",
		"1 regressed, 0 new, 0 improved, 0 gone (at least 100 calls per window, a change of 2x or more).",
		"| regressed | 3 | app | 100 → 100 | p95 1ms → p95 100ms | +4.95s | The plan changed at 2026-12-05 13:02 UTC, from \"Index Scan using a\\|b on t\" to \"Seq Scan on t\". |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}

	values := Analyze(collector.Comparison{By: "release", BeforeValue: "v1", AfterValue: "v2", PlanCapture: true}, Options{}).Markdown()
	if !strings.Contains(values, `## Queries in release "v2" compared with "v1"`) || !strings.Contains(values, "No query changed enough") {
		t.Errorf("values mode:\n%s", values)
	}
}
