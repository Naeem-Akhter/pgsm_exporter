package collector

import (
	"context"
	"testing"
	"time"
)

func TestOnBuckets(t *testing.T) {
	src := &fakeSource{version: "2.4.1", batches: [][]QueryStat{
		{{QueryID: 1, LastBucket: at(1), Calls: 2}, {QueryID: 2, LastBucket: at(2), Calls: 3}},
		{}, // nothing new
	}}
	cfg := testConfig
	var got [][]QueryStat
	cfg.OnBuckets = func(stats []QueryStat, bounds []float64) {
		got = append(got, stats)
		if len(bounds) == 0 {
			t.Error("no histogram bounds")
		}
	}
	c := New(src, cfg, quietLogger)
	for range 3 { // the third read fails
		c.Refresh(context.Background())
	}
	if len(got) != 1 || len(got[0]) != 2 {
		t.Errorf("OnBuckets got %+v; want one call with both rows", got)
	}
}

func TestRestoreHistory(t *testing.T) {
	cfg := testConfig
	cfg.CompareRetention = time.Hour
	src := &fakeSource{version: "2.4.1", batches: [][]QueryStat{
		{{QueryID: 1, LastBucket: at(12), Calls: 5}, {QueryID: 1, LastBucket: at(17), Calls: 7}},
	}}
	c := New(src, cfg, quietLogger)
	c.Refresh(context.Background())
	// Slot 10-15 has buckets from before and after the restart.
	c.Restore([]QueryStat{{QueryID: 1, LastBucket: at(5), Calls: 100}, {QueryID: 1, LastBucket: at(10), Calls: 10}, {QueryID: 2, LastBucket: at(10), Calls: 1}})

	k := queryKey{queryID: 1}
	for _, tt := range []struct {
		from, to int
		want     int64
	}{{5, 10, 100}, {10, 15, 15}, {15, 20, 7}} {
		if got := c.history.sum(at(tt.from), at(tt.to))[k]; got == nil || got.Calls != tt.want {
			t.Errorf("slots %d-%d: %+v, want %d calls", tt.from, tt.to, got, tt.want)
		}
	}
	if n := c.totals.byQuery[k].Calls; n != 12 {
		t.Errorf("counter = %d calls, want 12: restoring must not change counters", n)
	}

	// Without a comparison history there is nothing to restore into.
	New(src, testConfig, quietLogger).Restore([]QueryStat{{QueryID: 1, LastBucket: at(5)}})
}
