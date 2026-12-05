package collector

import (
	"context"
	"testing"
	"time"
)

// TestRunRefresh checks the background loop reads completed buckets with
// no scrape at all, and stops when its context is cancelled.
func TestRunRefresh(t *testing.T) {
	src := &fakeSource{
		version: "2.4.1",
		batches: [][]QueryStat{
			{{QueryID: 1, LastBucket: at(1), Calls: 2}},
			{{QueryID: 1, LastBucket: at(2), Calls: 3}},
		},
	}
	c := New(src, testConfig, quietLogger)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.RunRefresh(ctx, time.Millisecond)
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for c.Snapshot(1).LastBucket != at(2) {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("the background loop did not read both buckets")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done

	s := c.Snapshot(1)
	if s.TotalCalls != 5 {
		t.Errorf("calls = %d, want 5: each bucket added once", s.TotalCalls)
	}
}
