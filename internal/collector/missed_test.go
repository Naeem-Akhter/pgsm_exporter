package collector

import (
	"testing"
	"time"
)

func TestMissedBuckets(t *testing.T) {
	// The defaults: 10 buckets of 60 s, so 9 completed buckets are kept.
	cfg := BucketConfig{Duration: time.Minute, MaxBuckets: 10}
	t0 := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC) // 30 s into a bucket

	tests := []struct {
		name string
		prev time.Time
		now  time.Time
		want int64
	}{
		{"first read", time.Time{}, t0, 0},
		{"next scrape, same bucket", t0, t0.Add(15 * time.Second), 0},
		{"gap the ring still covers", t0, t0.Add(9 * time.Minute), 0},
		// 10 buckets completed; only the newest 9 are left.
		{"one bucket overwritten", t0, t0.Add(10 * time.Minute), 1},
		{"down for an hour", t0, t0.Add(time.Hour), 51},
		// Bucket boundaries, not elapsed time, decide: 9m31s crosses 10.
		{"just across a boundary", t0, t0.Add(9*time.Minute + 31*time.Second), 1},
		{"clock went backwards", t0, t0.Add(-time.Hour), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := missedBuckets(tt.prev, tt.now, cfg); got != tt.want {
				t.Errorf("missedBuckets = %d, want %d", got, tt.want)
			}
		})
	}
}
