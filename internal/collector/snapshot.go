package collector

import (
	"maps"
	"time"
)

// Snapshot is a copy of the collector's state for the advisors and the
// snapshot report. It holds no references into the live totals, so it
// can be read without the collector's lock.
type Snapshot struct {
	// Version is the pg_stat_monitor version seen by the last scrape; ""
	// before the first scrape or when the extension is missing.
	Version string
	// Settings are pg_stat_monitor's settings as of the last scrape that
	// could read them; zero before that.
	Settings BucketConfig
	// LastBucket is the start of the newest completed bucket ingested.
	LastBucket time.Time
	// Bounds are the latency histogram's upper bounds in seconds, in the
	// order of QueryStat.Resp; the last is +Inf.
	Bounds []float64
	// Tracked is the number of queries with totals, before any top-N cut.
	Tracked int
	// TotalCalls and TotalExecTimeMillis sum every tracked query.
	TotalCalls          int64
	TotalExecTimeMillis float64
	// Queries are the top queries, ranked like the metrics.
	Queries []QuerySnapshot
	// ErrorsBySQLCode counts failures of all queries since the exporter
	// started.
	ErrorsBySQLCode map[string]int64
	// MissedBuckets counts buckets overwritten before they were read.
	MissedBuckets int64
}

// QuerySnapshot is one query's totals plus what the exporter derived
// about it.
type QuerySnapshot struct {
	QueryStat
	PlanChanges int64 // times its most-used plan changed between buckets
	PlanShapes  int   // distinct plans seen, ignoring constants
	// Errors counts failed executions by SQLSTATE.
	Errors map[string]int64
}

// Snapshot returns a copy of the state behind the top n queries.
func (c *Collector) Snapshot(n int) Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	s := Snapshot{
		Version:         c.version,
		Settings:        c.settings,
		LastBucket:      c.totals.lastBucket,
		Bounds:          append([]float64(nil), c.bounds...),
		Tracked:         len(c.totals.byQuery),
		ErrorsBySQLCode: maps.Clone(c.totals.bySQLCode),
		MissedBuckets:   c.missedTotal,
	}
	if s.ErrorsBySQLCode == nil {
		s.ErrorsBySQLCode = map[string]int64{}
	}
	for _, q := range c.totals.byQuery {
		s.TotalCalls += q.Calls
		s.TotalExecTimeMillis += q.ExecTimeMillis
	}

	errs := map[queryKey]map[string]int64{}
	for k, e := range c.totals.byError {
		if errs[k.queryKey] == nil {
			errs[k.queryKey] = map[string]int64{}
		}
		errs[k.queryKey][k.sqlCode] = e.Count
	}
	for _, q := range c.totals.top(n) {
		k := queryKey{q.Datname, q.Username, q.QueryID}
		qs := QuerySnapshot{QueryStat: q, Errors: errs[k]}
		qs.Resp = append([]int64(nil), q.Resp...)
		if p, ok := c.totals.byPlan[k]; ok {
			qs.PlanChanges = p.changes
			qs.PlanShapes = len(p.shapes)
		}
		if qs.Errors == nil {
			qs.Errors = map[string]int64{}
		}
		s.Queries = append(s.Queries, qs)
	}
	return s
}
