package collector

import (
	"slices"
	"testing"
	"time"
)

// at returns a bucket start time n minutes after a fixed origin.
func at(n int) time.Time {
	return time.Date(2026, 1, 1, 0, n, 0, 0, time.UTC)
}

func TestTotalsAdd(t *testing.T) {
	tt := newTotals()
	tt.add([]QueryStat{
		{Datname: "app", Username: "alice", QueryID: 1, LastBucket: at(1), Calls: 2, ExecTimeMillis: 10},
		{Datname: "app", Username: "bob", QueryID: 1, LastBucket: at(1), Calls: 5},
	})
	tt.add([]QueryStat{
		{Datname: "app", Username: "alice", QueryID: 1, LastBucket: at(3), Calls: 3, ExecTimeMillis: 5},
	})

	got := tt.byQuery[queryKey{"app", "alice", 1}]
	if got.Calls != 5 || got.ExecTimeMillis != 15 || !got.LastBucket.Equal(at(3)) {
		t.Errorf("alice totals = %+v, want calls 5, exec 15, last bucket at(3)", *got)
	}
	if n := len(tt.byQuery); n != 2 {
		t.Errorf("tracked queries = %d, want 2 (same queryid, different user)", n)
	}
	if !tt.lastBucket.Equal(at(3)) {
		t.Errorf("lastBucket = %v, want at(3)", tt.lastBucket)
	}
}

func TestTotalsEvictIdle(t *testing.T) {
	tt := newTotals()
	tt.add([]QueryStat{
		{QueryID: 1, LastBucket: at(0)},  // idle for 60 minutes: evicted
		{QueryID: 2, LastBucket: at(30)}, // idle for 30 minutes: kept
		{QueryID: 3, LastBucket: at(60)},
	})
	tt.evictIdle(45 * time.Minute)

	for id, wantKept := range map[int64]bool{1: false, 2: true, 3: true} {
		_, kept := tt.byQuery[queryKey{queryID: id}]
		if kept != wantKept {
			t.Errorf("query %d kept = %v, want %v", id, kept, wantKept)
		}
	}
}

func TestTotalsTop(t *testing.T) {
	tt := newTotals()
	tt.add([]QueryStat{
		{QueryID: 1, LastBucket: at(1), ExecTimeMillis: 10},
		{QueryID: 2, LastBucket: at(1), ExecTimeMillis: 30},
		{QueryID: 3, LastBucket: at(1), ExecTimeMillis: 20},
		{QueryID: 4, LastBucket: at(1), ExecTimeMillis: 20}, // ties with 3
	})

	tests := []struct {
		n    int
		want []int64 // query IDs, in order
	}{
		{n: 1, want: []int64{2}},
		{n: 3, want: []int64{2, 3, 4}}, // tie broken by lower queryid
		{n: 10, want: []int64{2, 3, 4, 1}},
	}
	for _, tc := range tests {
		got := tt.top(tc.n)
		var ids []int64
		for _, q := range got {
			ids = append(ids, q.QueryID)
		}
		if !slices.Equal(ids, tc.want) {
			t.Errorf("top(%d) = %v, want %v", tc.n, ids, tc.want)
		}
	}
}

func TestTotalsResp(t *testing.T) {
	tt := newTotals()
	k := queryKey{queryID: 1}
	tt.add([]QueryStat{{QueryID: 1, LastBucket: at(1), Resp: []int64{1, 2, 3}}})
	tt.add([]QueryStat{{QueryID: 1, LastBucket: at(2), Resp: []int64{1, 0, 1}}})
	tt.add([]QueryStat{{QueryID: 1, LastBucket: at(3)}}) // no histogram: unchanged
	if got := tt.byQuery[k].Resp; !slices.Equal(got, []int64{2, 2, 4}) {
		t.Errorf("Resp = %v, want [2 2 4]", got)
	}
	// Different number of ranges: the old counts cannot be added to.
	tt.add([]QueryStat{{QueryID: 1, LastBucket: at(4), Resp: []int64{5, 5}}})
	if got := tt.byQuery[k].Resp; !slices.Equal(got, []int64{5, 5}) {
		t.Errorf("Resp after a settings change = %v, want [5 5]", got)
	}
}

// TestTopRecentLoad checks a query that was expensive long ago gives up
// its place to a newer one when ranking by recent load, but not when
// ranking by total time.
func TestTopRecentLoad(t *testing.T) {
	batches := [][]QueryStat{
		{{QueryID: 1, LastBucket: at(0), ExecTimeMillis: 10_000}},
		{{QueryID: 2, LastBucket: at(60), ExecTimeMillis: 4_000}},
	}
	for _, tt := range []struct {
		halfLife time.Duration
		want     int64
	}{
		{0, 1},                // lifetime: 10 s beats 4 s
		{15 * time.Minute, 2}, // 10 s an hour ago is now 0.625 s
	} {
		tot := newTotalsHalfLife(tt.halfLife)
		for _, b := range batches {
			tot.add(b)
		}
		if got := tot.top(1)[0].QueryID; got != tt.want {
			t.Errorf("half-life %v: top query = %d, want %d", tt.halfLife, got, tt.want)
		}
	}
}

// TestTopHysteresis checks an exported query keeps its place against a
// challenger with slightly more load, and loses it to a clearly bigger one.
func TestTopHysteresis(t *testing.T) {
	tot := newTotalsHalfLife(15 * time.Minute)
	tot.add([]QueryStat{{QueryID: 1, LastBucket: at(1), ExecTimeMillis: 1000}})
	tot.markExported(tot.top(1))

	tot.add([]QueryStat{{QueryID: 2, LastBucket: at(1), ExecTimeMillis: 1100}}) // +10%
	if got := tot.top(1)[0].QueryID; got != 1 {
		t.Fatalf("after a 10%% bigger challenger: top = %d, want 1 (kept)", got)
	}
	tot.markExported(tot.top(1))

	tot.add([]QueryStat{{QueryID: 2, LastBucket: at(1), ExecTimeMillis: 500}}) // now +60%
	if got := tot.top(1)[0].QueryID; got != 2 {
		t.Errorf("after a 60%% bigger challenger: top = %d, want 2", got)
	}
}
