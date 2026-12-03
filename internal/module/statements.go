package module

import (
	"cmp"
	"context"
	"flag"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// The pg_stat_statements module exports per-query statistics from
// pg_stat_statements, for servers where pg_stat_monitor is not
// available (most managed services) or runs next to it. Metric names
// start with pg_stat_statements_ and otherwise match the
// pg_stat_monitor_query_* metrics: same suffixes, same labels, same
// queryid (both use PostgreSQL's query_id), so dashboards and alerts
// switch between them by prefix. pg_stat_monitor-only data (latency
// histograms, errors, plans, application and comment attribution) has
// no equivalent here.

// StatementStat is one query's cumulative counters in pg_stat_statements,
// summed over its top-level and nested entries.
type StatementStat struct {
	Datname, Username string
	QueryID           int64
	Calls             int64
	ExecTimeMillis    float64
	Rows              int64
	SharedBlksHit     int64
	SharedBlksRead    int64
}

// StatementsInfo is pg_stat_statements_info.
type StatementsInfo struct {
	Dealloc    int64     // entries evicted because pg_stat_statements.max was reached
	StatsReset time.Time // last pg_stat_statements_reset() of all entries
}

// StatementsSource is the module's database boundary; tests use a fake.
type StatementsSource interface {
	Loaded(ctx context.Context) (loaded, installed bool, err error)
	Statements(ctx context.Context) ([]StatementStat, error)
	Info(ctx context.Context) (StatementsInfo, error)
}

var statementsTopN = 50

func init() {
	Register(Entry{
		Name:        "pg_stat_statements",
		Description: "per-query calls, time, rows and buffers from pg_stat_statements, for servers without pg_stat_monitor",
		Flags: func(fs *flag.FlagSet) {
			fs.IntVar(&statementsTopN, "collector.pg_stat_statements.top-n", statementsTopN,
				"Queries to export at most, ranked by execution time since the exporter started")
		},
		New: func(d Deps) Module { return NewStatements(PGStatements{d.Pool}, statementsTopN) },
	})
}

type stmtKey struct {
	datname, username string
	queryID           int64
}

// Statements is the pg_stat_statements module. pg_stat_statements'
// counters are cumulative but not monotonic: pg_stat_statements_reset()
// zeroes them, and entries are evicted when pg_stat_statements.max is
// reached and may come back from zero. The module therefore keeps its
// own totals from each entry's increase since the previous scrape, as
// the core does with pg_stat_monitor's buckets.
type Statements struct {
	src  StatementsSource
	topN int
	now  func() time.Time

	prev   map[stmtKey]StatementStat
	reset  time.Time
	primed bool
	totals map[stmtKey]*stmtTotal

	calls, execTime, rows, blksHit, blksRead *prometheus.Desc
	tracked, dealloc, resetTime              *prometheus.Desc
}

type stmtTotal struct {
	StatementStat
	lastActive time.Time
}

// NewStatements returns the module; topN caps the queries exported.
func NewStatements(src StatementsSource, topN int) *Statements {
	labels := []string{"datname", "username", "queryid"}
	since := " since the exporter started tracking the query."
	d := func(name, help string, l []string) *prometheus.Desc { return prometheus.NewDesc(name, help, l, nil) }
	return &Statements{
		src: src, topN: topN, now: time.Now,
		prev:      map[stmtKey]StatementStat{},
		totals:    map[stmtKey]*stmtTotal{},
		calls:     d("pg_stat_statements_query_calls_total", "Number of executions"+since, labels),
		execTime:  d("pg_stat_statements_query_exec_time_seconds_total", "Total execution time"+since, labels),
		rows:      d("pg_stat_statements_query_rows_total", "Rows returned or affected"+since, labels),
		blksHit:   d("pg_stat_statements_query_shared_blks_hit_total", "Shared buffer hits"+since, labels),
		blksRead:  d("pg_stat_statements_query_shared_blks_read_total", "Shared blocks read from disk or OS cache"+since, labels),
		tracked:   d("pg_stat_statements_tracked_queries", "Queries the exporter holds totals for (before the top-N cut).", nil),
		dealloc:   d("pg_stat_statements_dealloc", "Entries pg_stat_statements evicted because pg_stat_statements.max was reached, since its last reset; rising means max is too small.", nil),
		resetTime: d("pg_stat_statements_stats_reset_timestamp_seconds", "When pg_stat_statements_reset() last reset all entries.", nil),
	}
}

// Detect needs the library preloaded (its settings only exist then) and
// the extension created in the connected database.
func (s *Statements) Detect(ctx context.Context) (bool, string, error) {
	loaded, installed, err := s.src.Loaded(ctx)
	switch {
	case err != nil:
		return false, "", err
	case !loaded:
		return false, "pg_stat_statements is not in shared_preload_libraries", nil
	case !installed:
		return false, "extension pg_stat_statements is not created in this database (CREATE EXTENSION pg_stat_statements)", nil
	}
	return true, "", nil
}

// Describe sends the module's descriptors.
func (s *Statements) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{s.calls, s.execTime, s.rows, s.blksHit, s.blksRead, s.tracked, s.dealloc, s.resetTime} {
		ch <- d
	}
}

// Collect reads pg_stat_statements, adds each entry's increase to the
// totals and sends the top queries.
func (s *Statements) Collect(ctx context.Context, ch chan<- prometheus.Metric) error {
	info, err := s.src.Info(ctx)
	if err != nil {
		return err
	}
	stats, err := s.src.Statements(ctx)
	if err != nil {
		return err
	}
	s.add(stats, info.StatsReset)

	ch <- prometheus.MustNewConstMetric(s.dealloc, prometheus.GaugeValue, float64(info.Dealloc))
	ch <- prometheus.MustNewConstMetric(s.resetTime, prometheus.GaugeValue, float64(info.StatsReset.Unix()))
	ch <- prometheus.MustNewConstMetric(s.tracked, prometheus.GaugeValue, float64(len(s.totals)))
	for _, t := range s.top() {
		lv := []string{t.Datname, t.Username, queryID(t.QueryID)}
		c := func(d *prometheus.Desc, v float64) {
			ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, v, lv...)
		}
		c(s.calls, float64(t.Calls))
		c(s.execTime, t.ExecTimeMillis/1000)
		c(s.rows, float64(t.Rows))
		c(s.blksHit, float64(t.SharedBlksHit))
		c(s.blksRead, float64(t.SharedBlksRead))
	}
	return nil
}

// add turns cumulative counters into increases. The first read only
// sets the baseline, so history from before the exporter started is not
// one huge spike. A full reset (stats_reset moved) makes every current
// count new; an entry whose calls went down was evicted and came back,
// so all of its current counts are new.
func (s *Statements) add(stats []StatementStat, reset time.Time) {
	fullReset := s.primed && !reset.Equal(s.reset)
	cur := make(map[stmtKey]StatementStat, len(stats))
	for _, st := range stats {
		cur[stmtKey{st.Datname, st.Username, st.QueryID}] = st
	}
	if s.primed {
		now := s.now()
		for k, st := range cur {
			p, seen := s.prev[k]
			d := st
			if seen && !fullReset && st.Calls >= p.Calls {
				d = StatementStat{
					Calls: st.Calls - p.Calls, ExecTimeMillis: st.ExecTimeMillis - p.ExecTimeMillis,
					Rows: st.Rows - p.Rows, SharedBlksHit: st.SharedBlksHit - p.SharedBlksHit,
					SharedBlksRead: st.SharedBlksRead - p.SharedBlksRead,
				}
			}
			if d.Calls == 0 && d.ExecTimeMillis == 0 {
				continue
			}
			t := s.totals[k]
			if t == nil {
				t = &stmtTotal{StatementStat: StatementStat{Datname: k.datname, Username: k.username, QueryID: k.queryID}}
				s.totals[k] = t
			}
			t.Calls += d.Calls
			t.ExecTimeMillis += d.ExecTimeMillis
			t.Rows += d.Rows
			t.SharedBlksHit += d.SharedBlksHit
			t.SharedBlksRead += d.SharedBlksRead
			t.lastActive = now
		}
		cutoff := now.Add(-statementsIdle)
		for k, t := range s.totals {
			if t.lastActive.Before(cutoff) {
				delete(s.totals, k)
			}
		}
	}
	s.prev, s.reset, s.primed = cur, reset, true
}

// statementsIdle is how long a query's totals are kept without activity.
const statementsIdle = time.Hour

// top returns the topN queries by execution time since tracking started.
func (s *Statements) top() []StatementStat {
	all := make([]StatementStat, 0, len(s.totals))
	for _, t := range s.totals {
		all = append(all, t.StatementStat)
	}
	slices.SortFunc(all, func(a, b StatementStat) int {
		if c := cmp.Compare(b.ExecTimeMillis, a.ExecTimeMillis); c != 0 {
			return c
		}
		return cmp.Compare(a.QueryID, b.QueryID)
	})
	return all[:min(len(all), s.topN)]
}

// PGStatements implements StatementsSource with pgx.
type PGStatements struct{ Pool *pgxpool.Pool }

// Loaded reports whether the library is preloaded (its settings exist
// only then) and the extension is created in this database.
func (p PGStatements) Loaded(ctx context.Context) (loaded, installed bool, err error) {
	err = p.Pool.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM pg_settings WHERE name LIKE 'pg_stat_statements.%'),
       EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_stat_statements')`).Scan(&loaded, &installed)
	return loaded, installed, err
}

// statementsSQL sums each query over its top-level and nested entries.
// pg_read_all_stats sees every user's counters; the query text, which
// the module does not read, would need more.
const statementsSQL = `
SELECT coalesce(d.datname, ''), coalesce(r.rolname, ''), s.queryid,
       sum(s.calls)::bigint, sum(s.total_exec_time)::float8, sum(s.rows)::bigint,
       sum(s.shared_blks_hit)::bigint, sum(s.shared_blks_read)::bigint
FROM pg_stat_statements(false) s
LEFT JOIN pg_database d ON d.oid = s.dbid
LEFT JOIN pg_roles r ON r.oid = s.userid
WHERE s.queryid IS NOT NULL
GROUP BY 1, 2, 3`

// Statements runs statementsSQL.
func (p PGStatements) Statements(ctx context.Context) ([]StatementStat, error) {
	rows, err := p.Pool.Query(ctx, statementsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StatementStat
	for rows.Next() {
		var s StatementStat
		if err := rows.Scan(&s.Datname, &s.Username, &s.QueryID, &s.Calls, &s.ExecTimeMillis,
			&s.Rows, &s.SharedBlksHit, &s.SharedBlksRead); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Info reads pg_stat_statements_info (PostgreSQL 14+).
func (p PGStatements) Info(ctx context.Context) (StatementsInfo, error) {
	var i StatementsInfo
	err := p.Pool.QueryRow(ctx, `SELECT dealloc, stats_reset FROM pg_stat_statements_info`).Scan(&i.Dealloc, &i.StatsReset)
	return i, err
}
