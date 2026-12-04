package collector

import (
	"context"
	"time"
)

// Source is everything the Collector needs from the database, expressed as
// plain Go values. The real implementation (PGSource) runs SQL; tests use a
// fake, so the metric logic can be tested without a running PostgreSQL.
type Source interface {
	Ping(ctx context.Context) error
	// PGSMVersion returns the pg_stat_monitor version, or "" if the
	// extension is not installed in the connected database.
	PGSMVersion(ctx context.Context) (string, error)
	// CompletedBuckets returns per-query stats for every completed bucket
	// that started after the given time, one QueryStat per query and
	// bucket, with LastBucket set to that bucket's start. Each bucket is
	// final once completed, so the caller can add the result to running
	// totals and pass the newest LastBucket back in next time.
	CompletedBuckets(ctx context.Context, after time.Time) ([]QueryStat, error)
	// CompletedErrors returns failed executions per query and SQLSTATE,
	// summed over the completed buckets that started after "after" and no
	// later than upTo. The Collector passes the newest LastBucket of a
	// CompletedBuckets result as upTo, so both cover the same buckets.
	CompletedErrors(ctx context.Context, after, upTo time.Time) ([]ErrorStat, error)
	// CompletedPlans returns how often each query ran with each plan, per
	// completed bucket in the same (after, upTo] range as CompletedErrors.
	// It is empty unless pg_stat_monitor captures plans
	// (pgsm_enable_query_plan).
	CompletedPlans(ctx context.Context, after, upTo time.Time) ([]PlanStat, error)
	// CompletedWorkload returns load per database, application name and
	// SQL comments, for the same (after, upTo] range as CompletedErrors.
	CompletedWorkload(ctx context.Context, after, upTo time.Time) ([]WorkloadStat, error)
	// BucketConfig returns pg_stat_monitor's bucket settings and the
	// database's current time.
	BucketConfig(ctx context.Context) (BucketConfig, error)
	// HistogramBounds returns the upper bound, in seconds, of each range
	// of pg_stat_monitor's latency histogram, in the order of
	// QueryStat.Resp. The last one is +Inf.
	HistogramBounds(ctx context.Context) ([]float64, error)
}

// BucketConfig describes pg_stat_monitor's ring of buckets: it keeps
// MaxBuckets buckets of Duration each, so a bucket is overwritten
// MaxBuckets*Duration after it starts.
type BucketConfig struct {
	Duration        time.Duration // pg_stat_monitor.pgsm_bucket_time
	MaxBuckets      int           // pg_stat_monitor.pgsm_max_buckets
	PlanCapture     bool          // pg_stat_monitor.pgsm_enable_query_plan
	CommentsCapture bool          // pg_stat_monitor.pgsm_extract_comments
	NormalizedQuery bool          // pg_stat_monitor.pgsm_normalized_query
	Now             time.Time     // the database's clock when the settings were read
}

// ErrorStat counts one query's failed executions with one SQLSTATE.
type ErrorStat struct {
	Datname    string
	Username   string
	QueryID    int64
	SQLCode    string // SQLSTATE, e.g. "22012" for division by zero
	LastBucket time.Time
	Count      int64
}

// QueryStat is one query's statistics, summed over the rows pg_stat_monitor
// keeps per client IP, application, plan, etc. It is used both for the
// stats of new buckets and for the running totals built from them.
type QueryStat struct {
	Datname        string
	Username       string
	QueryID        int64
	LastBucket     time.Time // start of the newest bucket included
	Calls          int64
	ExecTimeMillis float64
	Rows           int64
	SharedBlksHit  int64
	SharedBlksRead int64
	// Resp counts executions per latency range (pg_stat_monitor's
	// resp_calls), one element per HistogramBounds entry.
	Resp []int64
}
