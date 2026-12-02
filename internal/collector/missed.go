package collector

import "time"

// missedBuckets returns how many buckets pg_stat_monitor overwrote
// between two successful reads at database times prev and now, before
// the exporter could count them.
//
// Buckets start at multiples of cfg.Duration. A read at time t counts
// every completed bucket, that is every bucket before the one t falls in.
// The ring holds cfg.MaxBuckets buckets: the current one and
// cfg.MaxBuckets-1 completed ones. So between the two reads,
// (start(now)-start(prev))/Duration buckets completed, and only the
// newest MaxBuckets-1 of them are still there to count.
//
// The result counts buckets, not lost queries: a bucket overwritten while
// the database was idle held nothing. Time is the database's clock, so
// clock skew with the exporter host does not matter.
func missedBuckets(prev, now time.Time, cfg BucketConfig) int64 {
	if prev.IsZero() || cfg.Duration <= 0 || cfg.MaxBuckets <= 0 {
		return 0
	}
	completed := int64(now.Truncate(cfg.Duration).Sub(prev.Truncate(cfg.Duration)) / cfg.Duration)
	if missed := completed - int64(cfg.MaxBuckets-1); missed > 0 {
		return missed
	}
	return 0
}
