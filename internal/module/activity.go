package module

import (
	"cmp"
	"context"
	"flag"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// The activity module answers "what are sessions doing right now, and
// which query is blocking the others?", keyed by the same queryid as the
// pg_stat_monitor metrics. It reads pg_stat_activity, pg_locks and
// pg_blocking_pids(); pg_read_all_stats is enough.

// SessionStat counts client sessions in one state.
type SessionStat struct {
	Datname, State, WaitEventType string
	QueryID                       int64 // 0 when unknown
	Sessions                      int64
}

// BlockStat counts sessions waiting for a lock held by sessions running
// (or, when idle in a transaction, last running) one query.
type BlockStat struct {
	Datname         string
	BlockingQueryID int64 // 0 when unknown
	BlockingState   string
	Blocked         int64
	MaxWaitSeconds  float64
}

// ActivitySource is the module's database boundary; tests use a fake.
type ActivitySource interface {
	QueryIDs(ctx context.Context) (string, error) // compute_query_id
	Sessions(ctx context.Context) ([]SessionStat, error)
	Blocking(ctx context.Context) ([]BlockStat, error)
}

var activityTopN = 20

func init() {
	Register(Entry{
		Name:        "activity",
		Description: "sessions by state and wait event, per query, and lock blocking by the blocking query (pg_stat_activity, pg_locks)",
		Flags: func(fs *flag.FlagSet) {
			fs.IntVar(&activityTopN, "collector.activity.top-n", activityTopN,
				"Per-query session and blocking series to export at most, each ranked by sessions")
		},
		New: func(d Deps) Module { return NewActivity(PGActivity{d.Pool}, activityTopN) },
	})
}

// Activity is the activity module.
type Activity struct {
	src      ActivitySource
	topN     int
	sessions *prometheus.Desc
	perQuery *prometheus.Desc
	blocked  *prometheus.Desc
	maxWait  *prometheus.Desc
}

// NewActivity returns the module; topN caps each per-query metric.
func NewActivity(src ActivitySource, topN int) *Activity {
	return &Activity{
		src:  src,
		topN: topN,
		sessions: prometheus.NewDesc("pg_stat_activity_sessions",
			"Client sessions by database, state and wait event type (empty when not waiting).",
			[]string{"datname", "state", "wait_event_type"}, nil),
		perQuery: prometheus.NewDesc("pg_stat_activity_query_sessions",
			"Non-idle client sessions per query (pg_stat_monitor's queryid), state and wait event type; the top --collector.activity.top-n.",
			[]string{"datname", "queryid", "state", "wait_event_type"}, nil),
		blocked: prometheus.NewDesc("pg_locks_blocked_sessions",
			"Sessions waiting for a lock held by a session running (or, idle in a transaction, last running) the given query; the top --collector.activity.top-n.",
			[]string{"datname", "blocking_queryid", "blocking_state"}, nil),
		maxWait: prometheus.NewDesc("pg_locks_blocked_max_wait_seconds",
			"Longest current lock wait among the sessions blocked by the given query.",
			[]string{"datname", "blocking_queryid", "blocking_state"}, nil),
	}
}

// Detect needs query ids: without compute_query_id the per-query
// metrics would all have an empty queryid.
func (a *Activity) Detect(ctx context.Context) (bool, string, error) {
	v, err := a.src.QueryIDs(ctx)
	if err != nil {
		return false, "", err
	}
	if v == "off" {
		return false, "compute_query_id is off, so sessions have no query id; set it to auto or on", nil
	}
	return true, "", nil
}

// Describe sends the module's descriptors.
func (a *Activity) Describe(ch chan<- *prometheus.Desc) {
	ch <- a.sessions
	ch <- a.perQuery
	ch <- a.blocked
	ch <- a.maxWait
}

// Collect reads sessions and lock waits and sends them as gauges.
func (a *Activity) Collect(ctx context.Context, ch chan<- prometheus.Metric) error {
	stats, err := a.src.Sessions(ctx)
	if err != nil {
		return err
	}
	blocks, err := a.src.Blocking(ctx)
	if err != nil {
		return err
	}

	type stateKey struct{ db, state, wait string }
	byState := map[stateKey]int64{}
	var perQuery []SessionStat
	for _, s := range stats {
		byState[stateKey{s.Datname, s.State, s.WaitEventType}] += s.Sessions
		if s.State != "idle" && s.QueryID != 0 {
			perQuery = append(perQuery, s)
		}
	}
	for k, n := range byState {
		ch <- prometheus.MustNewConstMetric(a.sessions, prometheus.GaugeValue, float64(n), k.db, k.state, k.wait)
	}

	slices.SortFunc(perQuery, func(x, y SessionStat) int {
		if c := cmp.Compare(y.Sessions, x.Sessions); c != 0 {
			return c
		}
		return cmp.Compare(x.QueryID, y.QueryID)
	})
	for _, s := range perQuery[:min(len(perQuery), a.topN)] {
		ch <- prometheus.MustNewConstMetric(a.perQuery, prometheus.GaugeValue, float64(s.Sessions),
			s.Datname, queryID(s.QueryID), s.State, s.WaitEventType)
	}

	slices.SortFunc(blocks, func(x, y BlockStat) int {
		if c := cmp.Compare(y.Blocked, x.Blocked); c != 0 {
			return c
		}
		return cmp.Compare(x.BlockingQueryID, y.BlockingQueryID)
	})
	for _, b := range blocks[:min(len(blocks), a.topN)] {
		lv := []string{b.Datname, queryID(b.BlockingQueryID), b.BlockingState}
		ch <- prometheus.MustNewConstMetric(a.blocked, prometheus.GaugeValue, float64(b.Blocked), lv...)
		ch <- prometheus.MustNewConstMetric(a.maxWait, prometheus.GaugeValue, b.MaxWaitSeconds, lv...)
	}
	return nil
}

// queryID formats a query id label; 0 (unknown) becomes "".
func queryID(id int64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

// PGActivity implements ActivitySource with pgx.
type PGActivity struct{ Pool *pgxpool.Pool }

// QueryIDs returns the compute_query_id setting.
func (p PGActivity) QueryIDs(ctx context.Context) (string, error) {
	var v string
	err := p.Pool.QueryRow(ctx, `SELECT current_setting('compute_query_id')`).Scan(&v)
	return v, err
}

// sessionsSQL groups client backends, other than the exporter's own.
const sessionsSQL = `
SELECT coalesce(datname, ''), coalesce(state, ''), coalesce(wait_event_type, ''),
       coalesce(query_id, 0), count(*)
FROM pg_stat_activity
WHERE backend_type = 'client backend'
  AND pid <> pg_backend_pid()
GROUP BY 1, 2, 3, 4`

// Sessions runs sessionsSQL.
func (p PGActivity) Sessions(ctx context.Context) ([]SessionStat, error) {
	rows, err := p.Pool.Query(ctx, sessionsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionStat
	for rows.Next() {
		var s SessionStat
		if err := rows.Scan(&s.Datname, &s.State, &s.WaitEventType, &s.QueryID, &s.Sessions); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// blockingSQL attributes each session waiting on a lock to the sessions
// directly blocking it (pg_blocking_pids), grouped by what those run.
// pg_blocking_pids takes the lock manager's locks briefly, so it is only
// called for sessions already waiting on a lock. waitstart is PG 14+.
const blockingSQL = `
SELECT coalesce(b.datname, ''), coalesce(b.query_id, 0), coalesce(b.state, ''),
       count(DISTINCT w.pid),
       coalesce(max(extract(epoch FROM clock_timestamp() - l.waitstart)), 0)::float8
FROM pg_stat_activity w
CROSS JOIN LATERAL unnest(pg_blocking_pids(w.pid)) AS bp(pid)
JOIN pg_stat_activity b ON b.pid = bp.pid
LEFT JOIN LATERAL (
    SELECT min(waitstart) AS waitstart FROM pg_locks WHERE pid = w.pid AND NOT granted
) l ON true
WHERE w.wait_event_type = 'Lock'
GROUP BY 1, 2, 3`

// Blocking runs blockingSQL.
func (p PGActivity) Blocking(ctx context.Context) ([]BlockStat, error) {
	rows, err := p.Pool.Query(ctx, blockingSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BlockStat
	for rows.Next() {
		var b BlockStat
		if err := rows.Scan(&b.Datname, &b.BlockingQueryID, &b.BlockingState, &b.Blocked, &b.MaxWaitSeconds); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
