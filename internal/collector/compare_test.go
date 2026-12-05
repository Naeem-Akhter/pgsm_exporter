package collector

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// groupSource adds GroupSource to fakeSource.
type groupSource struct {
	*fakeSource
	groups [][]GroupedQueryStat // returned by successive calls
	by     []GroupField
}

func (g *groupSource) CompletedQueryGroups(_ context.Context, _, _ time.Time, by GroupField) ([]GroupedQueryStat, error) {
	g.by = append(g.by, by)
	if len(g.groups) == 0 {
		return nil, nil
	}
	next := g.groups[0]
	g.groups = g.groups[1:]
	return next, nil
}

// perMinute returns one QueryStat per minute in [from, to) with the
// given calls and mean latency, all in the histogram's first range.
func perMinute(id int64, from, to, calls int, meanMs float64) []QueryStat {
	var out []QueryStat
	for m := from; m < to; m++ {
		out = append(out, QueryStat{QueryID: id, LastBucket: at(m), Calls: int64(calls),
			ExecTimeMillis: float64(calls) * meanMs, Rows: int64(calls), Resp: []int64{int64(calls), 0, 0}})
	}
	return out
}

func compareCollector(t *testing.T, lastMinute int) *Collector {
	t.Helper()
	stats := perMinute(1, 0, 30, 10, 0.5)                           // before: 0.5 ms
	stats = append(stats, perMinute(1, 60, lastMinute+1, 10, 5)...) // after: 5 ms
	stats = append(stats, perMinute(2, 60, lastMinute+1, 1, 1)...)  // only after
	const index, seq = "Index Scan using t_pkey on t\n  Index Cond: (id = 1)", "Seq Scan on t\n  Filter: (id = 1)"
	src := &fakeSource{
		version: "2.4.1", planCapture: true,
		batches: [][]QueryStat{stats},
		planBatches: [][]PlanStat{{
			{QueryID: 1, Bucket: at(0), Plan: index, Calls: 10},
			{QueryID: 1, Bucket: at(60), Plan: seq, Calls: 10},
		}},
	}
	cfg := testConfig
	cfg.CompareRetention = 2 * time.Hour
	c := New(src, cfg, quietLogger)
	if st := c.Refresh(context.Background()); st.Err != nil {
		t.Fatal(st.Err)
	}
	return c
}

func TestCompareWindows(t *testing.T) {
	c := compareCollector(t, 89)
	got, err := c.CompareWindows(30*time.Minute, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !got.AfterFrom.Equal(at(60)) || !got.AfterTo.Equal(at(90)) || !got.BeforeFrom.Equal(at(0)) || !got.BeforeTo.Equal(at(30)) {
		t.Errorf("windows = [%v, %v) vs [%v, %v)", got.BeforeFrom, got.BeforeTo, got.AfterFrom, got.AfterTo)
	}
	if !got.PlanCapture || len(got.Bounds) != 3 {
		t.Errorf("plan capture %v, bounds %v", got.PlanCapture, got.Bounds)
	}
	if len(got.Rows) != 2 {
		t.Fatalf("rows = %+v, want queries 1 and 2", got.Rows)
	}
	q1, q2 := got.Rows[0], got.Rows[1]
	if q1.Before.Calls != 300 || q1.After.Calls != 300 || q1.Before.ExecTimeMillis != 150 || q1.After.ExecTimeMillis != 1500 {
		t.Errorf("query 1 = %+v / %+v", q1.Before, q1.After)
	}
	if !slices.Equal(q1.After.Resp, []int64{300, 0, 0}) {
		t.Errorf("query 1 histogram = %v", q1.After.Resp)
	}
	if q1.PlanBefore != "Index Scan using t_pkey on t" || q1.PlanAfter != "Seq Scan on t" || !q1.PlanChangedAt.Equal(at(60)) {
		t.Errorf("query 1 plans %q -> %q at %v", q1.PlanBefore, q1.PlanAfter, q1.PlanChangedAt)
	}
	if q2.Before.Calls != 0 || q2.After.Calls != 30 || q2.PlanBefore != "" {
		t.Errorf("query 2 = %+v", q2)
	}
}

// TestCompareWindowsIncompleteSlot checks the newest slot is left out
// until its last bucket has been read.
func TestCompareWindowsIncompleteSlot(t *testing.T) {
	c := compareCollector(t, 87) // slot 85-90 has buckets 85 to 87 only
	got, err := c.CompareWindows(25*time.Minute, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !got.AfterTo.Equal(at(85)) || !got.BeforeFrom.Equal(at(0)) {
		t.Fatalf("after window ends %v, before starts %v", got.AfterTo, got.BeforeFrom)
	}
}

func TestCompareWindowsErrors(t *testing.T) {
	c := compareCollector(t, 89)
	var nc NotCoveredError
	if _, err := c.CompareWindows(30*time.Minute, 2*time.Hour); !errors.As(err, &nc) || !nc.Have.Equal(at(0)) {
		t.Errorf("offset beyond the data: err = %v", err)
	}
	if _, err := c.CompareWindows(7*time.Minute, time.Hour); err == nil {
		t.Error("window not a multiple of the slot length: no error")
	}
	if _, err := c.CompareValues("a", "b"); !errors.Is(err, ErrCompareByUnset) {
		t.Errorf("values without --pgsm.compare-by: err = %v", err)
	}

	off := New(&fakeSource{}, testConfig, quietLogger)
	if _, err := off.CompareWindows(time.Hour, time.Hour); !errors.Is(err, ErrCompareDisabled) {
		t.Errorf("retention 0: err = %v", err)
	}
	cfg := testConfig
	cfg.CompareRetention = time.Hour
	if _, err := New(&fakeSource{}, cfg, quietLogger).CompareWindows(time.Hour, time.Hour); !errors.Is(err, ErrNoData) {
		t.Errorf("nothing read yet: err = %v", err)
	}
}

func TestHistoryPrune(t *testing.T) {
	h := newHistory(15*time.Minute, 1)
	for m := 0; m <= 20; m += 5 {
		h.add([]QueryStat{
			{QueryID: 1, LastBucket: at(m), Calls: 1, ExecTimeMillis: 1},
			{QueryID: 2, LastBucket: at(m), Calls: 1, ExecTimeMillis: 2},
		})
	}
	var starts []string
	for _, sl := range h.slots {
		starts = append(starts, fmt.Sprintf("%d:%d", sl.start.Minute(), len(sl.queries)))
	}
	// Slots 0 and 5 are past the retention; closed slots keep only the
	// busiest query; the open one keeps both.
	if got := strings.Join(starts, " "); got != "10:1 15:1 20:2" {
		t.Errorf("slots (start:queries) = %s", got)
	}
	if w := h.sum(at(10), at(20))[queryKey{queryID: 2}]; w == nil || w.Calls != 2 {
		t.Errorf("query 2 over slots 10 and 15 = %+v", w)
	}
}

func TestWindowStatHistogram(t *testing.T) {
	tests := []struct {
		name string
		add  [][]int64
		want []int64
	}{
		{"summed", [][]int64{{1, 2}, {3, 4}}, []int64{4, 6}},
		{"one without", [][]int64{{1, 2}, nil}, nil},
		{"lengths differ", [][]int64{{1, 2}, {1, 2, 3}}, nil},
		{"stays off", [][]int64{nil, {1, 2}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var w WindowStat
			for _, r := range tt.add {
				w.add(QueryStat{Calls: 1, Resp: r})
			}
			if !slices.Equal(w.Resp, tt.want) {
				t.Errorf("Resp = %v, want %v", w.Resp, tt.want)
			}
		})
	}
}

func withFirst(s GroupedQueryStat, first time.Time) GroupedQueryStat {
	s.FirstBucket = first
	return s
}

func TestCompareValues(t *testing.T) {
	by := GroupField{Label: "release", CommentKey: "release"}
	g := func(v string, minute int, calls int64, ms float64) GroupedQueryStat {
		return GroupedQueryStat{QueryStat: QueryStat{QueryID: 1, LastBucket: at(minute), Calls: calls, ExecTimeMillis: ms}, Value: v}
	}
	src := &groupSource{
		fakeSource: &fakeSource{version: "2.4.1", batches: [][]QueryStat{
			{{QueryID: 1, LastBucket: at(1)}}, {{QueryID: 1, LastBucket: at(2)}}, {{QueryID: 1, LastBucket: at(3)}},
		}},
		groups: [][]GroupedQueryStat{
			{withFirst(g("v1", 1, 10, 10), at(0)), g("", 1, 5, 5)}, // rows without the key are ignored
			{g("v2", 2, 10, 50), g("v1", 2, 10, 10)},
			{g("v3", 3, 1, 1)},
		},
	}
	cfg := testConfig
	cfg.CompareBy, cfg.CompareValues = &by, 2
	c := New(src, cfg, quietLogger)
	for range 2 {
		c.Refresh(context.Background())
	}
	if len(src.by) != 2 || src.by[0] != by {
		t.Errorf("CompletedQueryGroups called with %v", src.by)
	}

	got, err := c.CompareValues("v1", "v2")
	if err != nil {
		t.Fatal(err)
	}
	if got.By != "release" || len(got.Rows) != 1 || got.Rows[0].Before.Calls != 20 || got.Rows[0].After.ExecTimeMillis != 50 {
		t.Errorf("comparison = %+v", got)
	}
	// Both last seen in minute 2: ties go by name.
	if len(got.Values) != 2 || got.Values[0].Value != "v1" || !got.Values[0].FirstSeen.Equal(at(0)) || !got.Values[1].FirstSeen.Equal(at(2)) {
		t.Errorf("values = %+v", got.Values)
	}

	// A third release pushes out the one seen least recently.
	c.Refresh(context.Background())
	if _, err := c.CompareValues("v1", "v3"); err == nil || !strings.Contains(err.Error(), "v3, v2") {
		t.Errorf("v1 evicted: err = %v", err)
	}
}

// TestCompareByNeedsGroupSource checks a Source without GroupSource
// leaves release comparison off instead of failing scrapes.
func TestCompareByNeedsGroupSource(t *testing.T) {
	cfg := testConfig
	cfg.CompareBy = &GroupField{Label: "application_name"}
	c := New(&fakeSource{version: "2.4.1", batches: [][]QueryStat{{{QueryID: 1, LastBucket: at(1)}}}}, cfg, quietLogger)
	if st := c.Refresh(context.Background()); st.Err != nil {
		t.Fatal(st.Err)
	}
	if _, err := c.CompareValuesHeld(); !errors.Is(err, ErrCompareByUnset) {
		t.Errorf("err = %v", err)
	}
}

func TestPlanSummary(t *testing.T) {
	tests := []struct{ plan, want string }{
		{"Seq Scan on orders\n  Filter: (status = 'open'::text)", "Seq Scan on orders"},
		{"Aggregate\n  ->  Index Only Scan using orders_status_idx on orders o\n        Index Cond: (status = 'x'::text)",
			"Aggregate > Index Only Scan using orders_status_idx on orders o"},
		{"Hash Join\n  Hash Cond: (o.cid = c.id)\n  ->  Seq Scan on orders o\n  ->  Hash\n        ->  Seq Scan on customers c\n  ->  Sort",
			"Hash Join > Seq Scan on orders o > Hash > Seq Scan on customers c"},
		{"Limit  (cost=0.00..1.00 rows=1 width=4)\n  ->  Result", "Limit > Result"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := PlanSummary(tt.plan); got != tt.want {
			t.Errorf("PlanSummary(%q) = %q, want %q", tt.plan, got, tt.want)
		}
	}
}

func TestShapeAt(t *testing.T) {
	p := &planState{}
	for i := range maxPlanEvents + 2 {
		p.record(at(i), uint64(i))
	}
	if _, _, ok := p.shapeAt(at(1)); ok {
		t.Error("shape known before the oldest event kept")
	}
	if s, when, ok := p.shapeAt(at(10).Add(30 * time.Second)); !ok || s != 10 || !when.Equal(at(10)) {
		t.Errorf("shapeAt = %d, %v, %v", s, when, ok)
	}
}
