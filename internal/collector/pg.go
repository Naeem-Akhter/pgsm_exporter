package collector

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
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

// completedBucketsSQL sums each (datname, username, queryid) per
// completed bucket that started after $1, over the rows pg_stat_monitor
// keeps per client, application and plan. One row per bucket, rather than
// one per query, lets the Collector place each bucket in its comparison
// windows. sum() of bigint returns numeric, hence the casts.
//
// resp_calls is a text[] of per-range counts, so it is summed element by
// element in a second step (resp). The CTE is used twice, so PostgreSQL
// materializes it: both steps see the same rows.
const completedBucketsSQL = `
WITH b AS (
    SELECT coalesce(datname, '') AS datname,
           coalesce(username, '') AS username,
           queryid, bucket_start_time, calls, total_exec_time, rows,
           shared_blks_hit, shared_blks_read, resp_calls
    FROM pg_stat_monitor
    WHERE bucket_done
      AND bucket_start_time > $1
),
resp AS (
    SELECT datname, username, queryid, bucket_start_time, array_agg(n ORDER BY i) AS resp
    FROM (
        SELECT datname, username, queryid, bucket_start_time, r.i, sum(r.n::bigint)::bigint AS n
        FROM b, unnest(b.resp_calls) WITH ORDINALITY AS r(n, i)
        GROUP BY datname, username, queryid, bucket_start_time, r.i
    ) per_range
    GROUP BY datname, username, queryid, bucket_start_time
)
SELECT b.datname, b.username, b.queryid,
       b.bucket_start_time,
       sum(b.calls)::bigint,
       sum(b.total_exec_time)::float8,
       sum(b.rows)::bigint,
       sum(b.shared_blks_hit)::bigint,
       sum(b.shared_blks_read)::bigint,
       coalesce(resp.resp, '{}')
FROM b
LEFT JOIN resp USING (datname, username, queryid, bucket_start_time)
GROUP BY b.datname, b.username, b.queryid, b.bucket_start_time, resp.resp
ORDER BY b.bucket_start_time`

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
			&q.Calls, &q.ExecTimeMillis, &q.Rows, &q.SharedBlksHit, &q.SharedBlksRead, &q.Resp); err != nil {
			return nil, err
		}
		stats = append(stats, q)
	}
	// rows.Next() returns false both at the end and on an error;
	// rows.Err() is nil only in the first case.
	return stats, rows.Err()
}

// bucketConfigSQL reads the bucket settings, whether plans and SQL
// comments are captured (pgsm_enable_query_plan, pgsm_extract_comments;
// any session may change those two) and whether query text is normalized
// (pgsm_normalized_query). Both are set at server start
// (they size shared memory), and any role may read them. pg_settings gives
// the bare number in the setting's base unit (seconds for the bucket
// time); current_setting() would format it with a unit, e.g. "1min".
const bucketConfigSQL = `
SELECT max(setting::int) FILTER (WHERE name = 'pg_stat_monitor.pgsm_bucket_time'),
       max(setting::int) FILTER (WHERE name = 'pg_stat_monitor.pgsm_max_buckets'),
       coalesce(bool_or(setting = 'on') FILTER (WHERE name = 'pg_stat_monitor.pgsm_enable_query_plan'), false),
       coalesce(bool_or(setting = 'on') FILTER (WHERE name = 'pg_stat_monitor.pgsm_extract_comments'), false),
       coalesce(bool_or(setting = 'on') FILTER (WHERE name = 'pg_stat_monitor.pgsm_normalized_query'), false),
       statement_timestamp()
FROM pg_settings
WHERE name IN ('pg_stat_monitor.pgsm_bucket_time', 'pg_stat_monitor.pgsm_max_buckets',
               'pg_stat_monitor.pgsm_enable_query_plan', 'pg_stat_monitor.pgsm_extract_comments',
               'pg_stat_monitor.pgsm_normalized_query')`

// BucketConfig runs bucketConfigSQL; see Source for the contract.
func (s PGSource) BucketConfig(ctx context.Context) (BucketConfig, error) {
	var seconds int
	var cfg BucketConfig
	err := s.Pool.QueryRow(ctx, bucketConfigSQL).Scan(&seconds, &cfg.MaxBuckets, &cfg.PlanCapture, &cfg.CommentsCapture, &cfg.NormalizedQuery, &cfg.Now)
	cfg.Duration = time.Duration(seconds) * time.Second
	return cfg, err
}

// HistogramBounds parses pg_stat_monitor's range() function, which
// describes each histogram range as text in milliseconds, e.g.
// "{{0.000 - 1.000}", " (1.000 - 2.778}", ..., " (100000.000 - ...}}".
// Ranges include their upper bound, as Prometheus "le" buckets do.
func (s PGSource) HistogramBounds(ctx context.Context) ([]float64, error) {
	var ranges []string
	if err := s.Pool.QueryRow(ctx, `SELECT range()`).Scan(&ranges); err != nil {
		return nil, err
	}
	return parseHistogramRanges(ranges)
}

// rangeUpper matches the upper end of one range() element: a number, or
// "..." for the open-ended last range.
var rangeUpper = regexp.MustCompile(`-\s*([0-9.]+|\.\.\.)\s*\}+\s*$`)

func parseHistogramRanges(ranges []string) ([]float64, error) {
	bounds := make([]float64, len(ranges))
	for i, r := range ranges {
		m := rangeUpper.FindStringSubmatch(r)
		if m == nil {
			return nil, fmt.Errorf("cannot parse histogram range %q", r)
		}
		if m[1] == "..." {
			if i != len(ranges)-1 {
				return nil, fmt.Errorf("open-ended histogram range %q is not the last", r)
			}
			bounds[i] = math.Inf(1)
			continue
		}
		// Parse the milliseconds as seconds directly ("2.445e-3"), not
		// as ms/1000: the division rounds twice and gives le labels such
		// as 0.0024449999999999997, which no SLO rule could match.
		sec, err := strconv.ParseFloat(m[1]+"e-3", 64)
		if err != nil {
			return nil, fmt.Errorf("histogram range %q: %w", r, err)
		}
		if i > 0 && sec <= bounds[i-1] {
			return nil, fmt.Errorf("histogram ranges are not increasing at %q", r)
		}
		bounds[i] = sec
	}
	return bounds, nil
}

// completedErrorsSQL counts failed executions. pg_stat_monitor records a
// statement that fails with ERROR or worse (elevel >= 21) on a row of its
// own, with the SQLSTATE in sqlcode and the failures in calls.
const completedErrorsSQL = `
SELECT coalesce(datname, ''),
       coalesce(username, ''),
       queryid,
       sqlcode,
       max(bucket_start_time),
       sum(calls)::bigint
FROM pg_stat_monitor
WHERE bucket_done
  AND bucket_start_time > $1
  AND bucket_start_time <= $2
  AND elevel >= 21
  AND sqlcode <> ''
GROUP BY datname, username, queryid, sqlcode`

// CompletedErrors runs completedErrorsSQL; see Source for the contract.
func (s PGSource) CompletedErrors(ctx context.Context, after, upTo time.Time) ([]ErrorStat, error) {
	rows, err := s.Pool.Query(ctx, completedErrorsSQL, after, upTo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var stats []ErrorStat
	for rows.Next() {
		var e ErrorStat
		if err := rows.Scan(&e.Datname, &e.Username, &e.QueryID, &e.SQLCode, &e.LastBucket, &e.Count); err != nil {
			return nil, err
		}
		stats = append(stats, e)
	}
	return stats, rows.Err()
}

// completedPlansSQL counts calls per query, bucket and plan text. The
// plan text, not planid, is returned: planid hashes the plan including
// its constants, so the Collector fingerprints the text itself (see
// planShape). query_plan is NULL unless pgsm_enable_query_plan is on.
const completedPlansSQL = `
SELECT coalesce(datname, ''),
       coalesce(username, ''),
       queryid,
       bucket_start_time,
       query_plan,
       sum(calls)::bigint
FROM pg_stat_monitor
WHERE bucket_done
  AND bucket_start_time > $1
  AND bucket_start_time <= $2
  AND query_plan IS NOT NULL
  AND query_plan <> ''
GROUP BY datname, username, queryid, bucket_start_time, query_plan`

// CompletedPlans runs completedPlansSQL; see Source for the contract.
func (s PGSource) CompletedPlans(ctx context.Context, after, upTo time.Time) ([]PlanStat, error) {
	rows, err := s.Pool.Query(ctx, completedPlansSQL, after, upTo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var stats []PlanStat
	for rows.Next() {
		var p PlanStat
		if err := rows.Scan(&p.Datname, &p.Username, &p.QueryID, &p.Bucket, &p.Plan, &p.Calls); err != nil {
			return nil, err
		}
		stats = append(stats, p)
	}
	return stats, rows.Err()
}

// completedWorkloadSQL sums load per database, application name and SQL
// comments. comments is NULL or empty unless pgsm_extract_comments is on.
// resp_calls is summed range by range, as in completedBucketsSQL.
const completedWorkloadSQL = `
WITH b AS (
    SELECT coalesce(datname, '') AS datname,
           coalesce(application_name, '') AS application_name,
           coalesce(comments, '') AS comments,
           bucket_start_time, calls, total_exec_time, rows, resp_calls
    FROM pg_stat_monitor
    WHERE bucket_done
      AND bucket_start_time > $1
      AND bucket_start_time <= $2
),
resp AS (
    SELECT datname, application_name, comments, array_agg(n ORDER BY i) AS resp
    FROM (
        SELECT datname, application_name, comments, r.i, sum(r.n::bigint)::bigint AS n
        FROM b, unnest(b.resp_calls) WITH ORDINALITY AS r(n, i)
        GROUP BY datname, application_name, comments, r.i
    ) per_range
    GROUP BY datname, application_name, comments
)
SELECT b.datname, b.application_name, b.comments,
       max(b.bucket_start_time),
       sum(b.calls)::bigint,
       sum(b.total_exec_time)::float8,
       sum(b.rows)::bigint,
       coalesce(resp.resp, '{}')
FROM b
LEFT JOIN resp USING (datname, application_name, comments)
GROUP BY b.datname, b.application_name, b.comments, resp.resp`

// CompletedWorkload runs completedWorkloadSQL; see Source for the contract.
func (s PGSource) CompletedWorkload(ctx context.Context, after, upTo time.Time) ([]WorkloadStat, error) {
	rows, err := s.Pool.Query(ctx, completedWorkloadSQL, after, upTo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var stats []WorkloadStat
	for rows.Next() {
		var w WorkloadStat
		if err := rows.Scan(&w.Datname, &w.ApplicationName, &w.Comments, &w.LastBucket,
			&w.Calls, &w.ExecTimeMillis, &w.Rows, &w.Resp); err != nil {
			return nil, err
		}
		stats = append(stats, w)
	}
	return stats, rows.Err()
}

// completedGroupsSQL sums each query per value of the comparison key,
// over the completed buckets in ($1, $2]. $3 is empty to split by
// application_name, or a regular expression whose first group extracts an
// sqlcommenter value from the comments column. pg_stat_monitor keeps one
// row per application name, but not per comment: a row's comments are
// those of its first execution in the bucket, so a comment key is exact
// only once a release has fully rolled out.
const completedGroupsSQL = `
WITH b AS (
    SELECT coalesce(datname, '') AS datname,
           coalesce(username, '') AS username,
           queryid, bucket_start_time,
           CASE WHEN $3::text = '' THEN coalesce(application_name, '')
                ELSE coalesce(substring(comments FROM $3::text), '') END AS value,
           calls, total_exec_time, rows, shared_blks_hit, shared_blks_read, resp_calls
    FROM pg_stat_monitor
    WHERE bucket_done
      AND bucket_start_time > $1
      AND bucket_start_time <= $2
),
v AS (
    SELECT * FROM b WHERE value <> ''
),
resp AS (
    SELECT datname, username, queryid, value, array_agg(n ORDER BY i) AS resp
    FROM (
        SELECT datname, username, queryid, value, r.i, sum(r.n::bigint)::bigint AS n
        FROM v, unnest(v.resp_calls) WITH ORDINALITY AS r(n, i)
        GROUP BY datname, username, queryid, value, r.i
    ) per_range
    GROUP BY datname, username, queryid, value
)
SELECT v.datname, v.username, v.queryid, v.value,
       min(v.bucket_start_time),
       max(v.bucket_start_time),
       sum(v.calls)::bigint,
       sum(v.total_exec_time)::float8,
       sum(v.rows)::bigint,
       sum(v.shared_blks_hit)::bigint,
       sum(v.shared_blks_read)::bigint,
       coalesce(resp.resp, '{}')
FROM v
LEFT JOIN resp USING (datname, username, queryid, value)
GROUP BY v.datname, v.username, v.queryid, v.value, resp.resp`

// commentValuePattern returns the PostgreSQL regular expression that
// extracts key's value from sqlcommenter comments such as
// /*release='v42',route='%2Forders'*/. key is a validated label name, so
// it needs no escaping.
func commentValuePattern(key string) string {
	return `(?:^|[^A-Za-z0-9_.-])` + key + `\s*=\s*'((?:[^'\\]|\\.)*)'`
}

// CompletedQueryGroups runs completedGroupsSQL; see GroupSource.
func (s PGSource) CompletedQueryGroups(ctx context.Context, after, upTo time.Time, by GroupField) ([]GroupedQueryStat, error) {
	pattern := ""
	if by.CommentKey != "" {
		pattern = commentValuePattern(by.CommentKey)
	}
	rows, err := s.Pool.Query(ctx, completedGroupsSQL, after, upTo, pattern)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var stats []GroupedQueryStat
	for rows.Next() {
		var g GroupedQueryStat
		if err := rows.Scan(&g.Datname, &g.Username, &g.QueryID, &g.Value, &g.FirstBucket, &g.LastBucket,
			&g.Calls, &g.ExecTimeMillis, &g.Rows, &g.SharedBlksHit, &g.SharedBlksRead, &g.Resp); err != nil {
			return nil, err
		}
		if by.CommentKey != "" {
			g.Value = decodeCommentValue(g.Value)
		}
		stats = append(stats, g)
	}
	return stats, rows.Err()
}

// QueryInfo describes one queryid as pg_stat_monitor currently retains
// it: the text and plan of its newest execution, and who ran it.
type QueryInfo struct {
	QueryID      int64
	Query        string // as pg_stat_monitor stores it; see pgsm_normalized_query
	Command      string // SELECT, INSERT, ...
	Relations    []string
	Plan         string // newest captured plan; "" without pgsm_enable_query_plan
	Databases    []string
	Users        []string
	Applications []string
	LastSeen     time.Time // start of the newest bucket that has the query
}

// queryInfoSQL reads one queryid from every retained bucket, done or
// not, so a query that is running right now can be looked up too.
const queryInfoSQL = `
WITH r AS (
    SELECT * FROM pg_stat_monitor WHERE queryid = $1
),
newest AS (
    SELECT * FROM r ORDER BY bucket_start_time DESC LIMIT 1
)
SELECT newest.query,
       -- Some rows of older pg_stat_monitor releases leave it empty.
       coalesce((SELECT cmd_type_text FROM r
                 WHERE cmd_type_text <> '' ORDER BY bucket_start_time DESC LIMIT 1), ''),
       coalesce(newest.relations, '{}'),
       coalesce((SELECT query_plan FROM r
                 WHERE query_plan <> '' ORDER BY bucket_start_time DESC LIMIT 1), ''),
       (SELECT array_agg(DISTINCT coalesce(datname, '') ORDER BY coalesce(datname, '')) FROM r),
       (SELECT array_agg(DISTINCT coalesce(username, '') ORDER BY coalesce(username, '')) FROM r),
       (SELECT array_agg(DISTINCT coalesce(application_name, '') ORDER BY coalesce(application_name, '')) FROM r),
       newest.bucket_start_time
FROM newest`

// QueryInfo runs queryInfoSQL. found is false when pg_stat_monitor no
// longer (or never) retained the query.
func (s PGSource) QueryInfo(ctx context.Context, queryID int64) (info QueryInfo, found bool, err error) {
	info.QueryID = queryID
	err = s.Pool.QueryRow(ctx, queryInfoSQL, queryID).Scan(&info.Query, &info.Command, &info.Relations,
		&info.Plan, &info.Databases, &info.Users, &info.Applications, &info.LastSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		return info, false, nil
	}
	return info, err == nil, err
}
