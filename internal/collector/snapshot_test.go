package collector

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestSnapshot(t *testing.T) {
	if s := New(&fakeSource{}, testConfig, quietLogger).Snapshot(10); s.Version != "" || s.Tracked != 0 || s.Queries != nil {
		t.Errorf("before any scrape: %+v", s)
	}

	src := &fakeSource{
		version: "2.4.1",
		batches: [][]QueryStat{{
			{QueryID: 7, LastBucket: at(1), Calls: 3, ExecTimeMillis: 30, Resp: []int64{1, 2, 0}},
			{QueryID: 8, LastBucket: at(1), Calls: 1, ExecTimeMillis: 10},
		}},
		errBatches: [][]ErrorStat{{{QueryID: 7, SQLCode: "22012", LastBucket: at(1), Count: 2}}},
		// Read at minute 1, then 30 minutes later: 10 one-minute buckets
		// retained, so buckets were missed.
		nows: []time.Time{at(1), at(31)},
	}
	c := New(src, testConfig, quietLogger)
	testutil.CollectAndCount(c)
	src.batches = [][]QueryStat{{}}
	testutil.CollectAndCount(c)

	s := c.Snapshot(1)
	want := Snapshot{
		Version:             "2.4.1",
		Settings:            BucketConfig{Duration: time.Minute, MaxBuckets: 10, Now: at(31)},
		LastBucket:          at(1),
		Bounds:              []float64{0.001, 0.01, math.Inf(1)},
		Tracked:             2,
		TotalCalls:          4,
		TotalExecTimeMillis: 40,
		Queries: []QuerySnapshot{{
			QueryStat: QueryStat{QueryID: 7, LastBucket: at(1), Calls: 3, ExecTimeMillis: 30, Resp: []int64{1, 2, 0}},
			Errors:    map[string]int64{"22012": 2},
		}},
		ErrorsBySQLCode: map[string]int64{"22012": 2},
		MissedBuckets:   s.MissedBuckets,
	}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("Snapshot =\n%+v\nwant\n%+v", s, want)
	}
	if s.MissedBuckets == 0 {
		t.Error("MissedBuckets = 0 after a 30-minute gap with 10 minutes of retention")
	}

	// A copy: changing it must not change the collector.
	s.Queries[0].Resp[0] = 99
	s.ErrorsBySQLCode["22012"] = 99
	s.Bounds[0] = 99
	if again := c.Snapshot(1); again.Queries[0].Resp[0] != 1 || again.ErrorsBySQLCode["22012"] != 2 || again.Bounds[0] != 0.001 {
		t.Errorf("Snapshot shares memory with the collector: %+v", again)
	}
}
