package collector

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PGSource implements Source against a real PostgreSQL via pgx.
type PGSource struct {
	Pool *pgxpool.Pool
}

// Ping checks that PostgreSQL is reachable, connecting if needed.
func (s PGSource) Ping(ctx context.Context) error {
	return s.Pool.Ping(ctx)
}

// PGSMVersion returns the full pg_stat_monitor version (e.g. "2.4.1"),
// or "" if the extension is not installed in the connected database.
func (s PGSource) PGSMVersion(ctx context.Context) (string, error) {
	var installed bool
	err := s.Pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_stat_monitor')`,
	).Scan(&installed)
	if err != nil || !installed {
		return "", err
	}
	// The function only exists once the extension is installed.
	var version string
	err = s.Pool.QueryRow(ctx, `SELECT pg_stat_monitor_version()`).Scan(&version)
	return version, err
}

// completedBucketsSQL sums each (datname, username, queryid) over the
// completed buckets that started after $1. sum() of bigint returns
// numeric, hence the casts.
const completedBucketsSQL = `
SELECT coalesce(datname, ''),
       coalesce(username, ''),
       queryid,
       max(bucket_start_time),
       sum(calls)::bigint,
       sum(total_exec_time)::float8,
       sum(rows)::bigint,
       sum(shared_blks_hit)::bigint,
       sum(shared_blks_read)::bigint
FROM pg_stat_monitor
WHERE bucket_done
  AND bucket_start_time > $1
GROUP BY datname, username, queryid`

// CompletedBuckets runs completedBucketsSQL; see Source for the contract.
func (s PGSource) CompletedBuckets(ctx context.Context, after time.Time) ([]QueryStat, error) {
	rows, err := s.Pool.Query(ctx, completedBucketsSQL, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var stats []QueryStat
	for rows.Next() {
		var q QueryStat
		if err := rows.Scan(&q.Datname, &q.Username, &q.QueryID, &q.LastBucket,
			&q.Calls, &q.ExecTimeMillis, &q.Rows, &q.SharedBlksHit, &q.SharedBlksRead); err != nil {
			return nil, err
		}
		stats = append(stats, q)
	}
	// rows.Next() returns false both at the end and on an error;
	// rows.Err() is nil only in the first case.
	return stats, rows.Err()
}

// bucketConfigSQL reads the bucket settings. Both are set at server start
// (they size shared memory), and any role may read them. pg_settings gives
// the bare number in the setting's base unit (seconds for the bucket
// time); current_setting() would format it with a unit, e.g. "1min".
const bucketConfigSQL = `
SELECT max(setting::int) FILTER (WHERE name = 'pg_stat_monitor.pgsm_bucket_time'),
       max(setting::int) FILTER (WHERE name = 'pg_stat_monitor.pgsm_max_buckets'),
       statement_timestamp()
FROM pg_settings
WHERE name IN ('pg_stat_monitor.pgsm_bucket_time', 'pg_stat_monitor.pgsm_max_buckets')`

// BucketConfig runs bucketConfigSQL; see Source for the contract.
func (s PGSource) BucketConfig(ctx context.Context) (BucketConfig, error) {
	var seconds int
	var cfg BucketConfig
	err := s.Pool.QueryRow(ctx, bucketConfigSQL).Scan(&seconds, &cfg.MaxBuckets, &cfg.Now)
	cfg.Duration = time.Duration(seconds) * time.Second
	return cfg, err
}
