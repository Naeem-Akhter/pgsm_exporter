// Package compare explains how queries changed between two windows: the
// last hour against the same hour a day earlier, or one release against
// another. It ranks the queries that got slower by the extra database
// time the slowdown cost, and names the likely cause from what
// pg_stat_monitor records: a plan change, more rows per call, more reads
// from disk, or more calls.
package compare

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// Options are the thresholds of a comparison.
type Options struct {
	// MinCalls: a query needs at least this many calls in a window for
	// its latency there to count.
	MinCalls int64 `json:"min_calls"`
	// Factor: latency must rise (or fall) by at least this factor for a
	// query to count as regressed (or improved).
	Factor float64 `json:"factor"`
	// Limit caps the queries returned.
	Limit int `json:"limit"`
	// All includes unchanged queries.
	All bool `json:"all"`
}

// Defaults for Options.
const (
	DefaultMinCalls = 100
	DefaultFactor   = 2.0
	DefaultLimit    = 20
)

// withDefaults fills zero fields.
func (o Options) withDefaults() Options {
	if o.MinCalls <= 0 {
		o.MinCalls = DefaultMinCalls
	}
	if o.Factor <= 1 {
		o.Factor = DefaultFactor
	}
	if o.Limit <= 0 {
		o.Limit = DefaultLimit
	}
	return o
}

// Statuses of a query.
const (
	Regressed = "regressed"
	New       = "new"
	Improved  = "improved"
	Gone      = "gone"
	Unchanged = "unchanged"
)

// Side is one query in one window.
type Side struct {
	Calls           int64   `json:"calls"`
	ExecTimeSeconds float64 `json:"exec_time_seconds"`
	MeanMillis      float64 `json:"mean_ms"`
	// P95Millis is the 95th percentile from pg_stat_monitor's histogram,
	// as the upper bound of its range; nil without a histogram.
	P95Millis *float64 `json:"p95_ms,omitempty"`
	// P95AtLeast is true when the 95th percentile is in the open-ended
	// last range, so P95Millis is a lower bound.
	P95AtLeast   bool    `json:"p95_at_least,omitempty"`
	RowsPerCall  float64 `json:"rows_per_call"`
	ReadsPerCall float64 `json:"shared_blks_read_per_call"`
	// CacheHitRatio is shared buffer hits over all shared block accesses;
	// nil when the query touched no shared blocks.
	CacheHitRatio *float64 `json:"cache_hit_ratio,omitempty"`
	// Plan summarizes the most-used plan at the end of the window.
	Plan string `json:"plan,omitempty"`
}

// Query is one query in a comparison.
type Query struct {
	QueryID  string `json:"queryid" jsonschema:"pg_stat_monitor queryid, as in the queryid label of the metrics"`
	Datname  string `json:"datname"`
	Username string `json:"username"`
	Status   string `json:"status" jsonschema:"regressed, new, improved, gone or unchanged"`
	Before   Side   `json:"before"`
	After    Side   `json:"after"`
	// Ratio is After over Before, of the 95th percentile when both
	// windows have a usable one, else of the mean.
	Ratio   float64 `json:"ratio,omitempty"`
	RatioOf string  `json:"ratio_of,omitempty" jsonschema:"p95 or mean"`
	// ExtraTimeSeconds is the database time the change cost in the After
	// window: its calls times the change in mean latency. Negative for an
	// improvement.
	ExtraTimeSeconds float64    `json:"extra_time_seconds"`
	PlanChanged      bool       `json:"plan_changed"`
	PlanChangedAt    *time.Time `json:"plan_changed_at,omitempty"`
	// Cause is the likeliest explanation found, in one sentence.
	Cause string `json:"cause,omitempty"`
}

// Window describes one side of the comparison.
type Window struct {
	From  *time.Time `json:"from,omitempty"`
	To    *time.Time `json:"to,omitempty"`
	Value string     `json:"value,omitempty" jsonschema:"value of the compare-by key, e.g. a release"`
}

// Value is one value of the compare-by key the exporter holds.
type Value struct {
	Value     string    `json:"value"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
}

// Result is a comparison.
type Result struct {
	// Target is the server's name with --config.targets.
	Target     string   `json:"target,omitempty" jsonschema:"the PostgreSQL server compared, when the exporter watches several"`
	Mode       string   `json:"mode" jsonschema:"windows (time baseline) or values (two values of the compare-by key)"`
	By         string   `json:"by,omitempty"`
	Before     Window   `json:"before"`
	After      Window   `json:"after"`
	Thresholds Options  `json:"thresholds"`
	Counts     Counts   `json:"counts"`
	Queries    []Query  `json:"queries"`
	Values     []Value  `json:"values,omitempty"`
	Notes      []string `json:"notes,omitempty"`
}

// Counts are the number of queries per status, before Limit.
type Counts struct {
	Regressed int `json:"regressed"`
	New       int `json:"new"`
	Improved  int `json:"improved"`
	Gone      int `json:"gone"`
	Unchanged int `json:"unchanged"`
}

// Analyze turns a collector.Comparison into ranked, explained queries.
func Analyze(c collector.Comparison, o Options) Result {
	o = o.withDefaults()
	windows := c.By == ""
	r := Result{Thresholds: o, Queries: []Query{}}
	if windows {
		r.Mode = "windows"
		r.Before = Window{From: ptr(c.BeforeFrom.UTC()), To: ptr(c.BeforeTo.UTC())}
		r.After = Window{From: ptr(c.AfterFrom.UTC()), To: ptr(c.AfterTo.UTC())}
	} else {
		r.Mode, r.By = "values", c.By
		r.Before, r.After = Window{Value: c.BeforeValue}, Window{Value: c.AfterValue}
		for _, v := range c.Values {
			r.Values = append(r.Values, Value{Value: v.Value, FirstSeen: v.FirstSeen.UTC(), LastSeen: v.LastSeen.UTC()})
		}
		r.Notes = append(r.Notes, "Release windows differ in length, so calls are not compared, only latency, rows and cache use per call.")
	}
	if !c.PlanCapture {
		r.Notes = append(r.Notes, "pg_stat_monitor does not capture plans (pgsm_enable_query_plan = off), so plan changes cannot be seen.")
	}

	var all []Query
	for _, row := range c.Rows {
		q := analyze(row, c.Bounds, o, windows)
		switch q.Status {
		case Regressed:
			r.Counts.Regressed++
		case New:
			r.Counts.New++
		case Improved:
			r.Counts.Improved++
		case Gone:
			r.Counts.Gone++
		default:
			r.Counts.Unchanged++
			if !o.All {
				continue
			}
		}
		all = append(all, q)
	}
	slices.SortFunc(all, compareQueries)
	if len(all) > o.Limit {
		all = all[:o.Limit]
	}
	if all != nil {
		r.Queries = all
	}
	return r
}

// statusRank orders the statuses in a result.
var statusRank = map[string]int{Regressed: 0, New: 1, Improved: 2, Gone: 3, Unchanged: 4}

// compareQueries puts the costliest regressions first, then new queries
// by their time, improvements by time saved, and the rest by time before.
func compareQueries(a, b Query) int {
	if c := cmp.Compare(statusRank[a.Status], statusRank[b.Status]); c != 0 {
		return c
	}
	var c int
	switch a.Status {
	case Regressed:
		c = cmp.Compare(b.ExtraTimeSeconds, a.ExtraTimeSeconds)
	case Improved:
		c = cmp.Compare(a.ExtraTimeSeconds, b.ExtraTimeSeconds)
	case New:
		c = cmp.Compare(b.After.ExecTimeSeconds, a.After.ExecTimeSeconds)
	default:
		c = cmp.Compare(b.Before.ExecTimeSeconds, a.Before.ExecTimeSeconds)
	}
	if c != 0 {
		return c
	}
	return cmp.Compare(a.QueryID, b.QueryID)
}

func analyze(row collector.ComparisonRow, bounds []float64, o Options, windows bool) Query {
	q := Query{
		QueryID: strconv.FormatInt(row.QueryID, 10), Datname: row.Datname, Username: row.Username,
		Before: side(row.Before, bounds, row.PlanBefore), After: side(row.After, bounds, row.PlanAfter),
	}
	if !row.PlanChangedAt.IsZero() {
		q.PlanChanged = true
		q.PlanChangedAt = ptr(row.PlanChangedAt.UTC())
	}
	enoughBefore, enoughAfter := row.Before.Calls >= o.MinCalls, row.After.Calls >= o.MinCalls
	switch {
	case !enoughBefore && !enoughAfter:
		q.Status = Unchanged
		return q
	case row.Before.Calls == 0:
		q.Status = New
		return q
	case row.After.Calls == 0:
		q.Status = Gone
		return q
	case !enoughBefore || !enoughAfter:
		q.Status = Unchanged // too few calls on one side to judge latency
		return q
	}
	q.ExtraTimeSeconds = float64(row.After.Calls) * (q.After.MeanMillis - q.Before.MeanMillis) / 1000
	q.Ratio, q.RatioOf = ratio(q.Before, q.After)
	switch {
	case q.Ratio >= o.Factor && q.ExtraTimeSeconds > 0:
		q.Status = Regressed
		q.Cause = cause(q, row, o, windows)
	case q.Ratio > 0 && q.Ratio <= 1/o.Factor && q.ExtraTimeSeconds < 0:
		q.Status = Improved
		if q.PlanChanged {
			q.Cause = planCause(q)
		}
	default:
		q.Status = Unchanged
	}
	return q
}

func side(w collector.WindowStat, bounds []float64, plan string) Side {
	s := Side{Calls: w.Calls, ExecTimeSeconds: w.ExecTimeMillis / 1000, Plan: plan}
	if w.Calls > 0 {
		s.MeanMillis = w.ExecTimeMillis / float64(w.Calls)
		s.RowsPerCall = float64(w.Rows) / float64(w.Calls)
		s.ReadsPerCall = float64(w.SharedBlksRead) / float64(w.Calls)
	}
	if p, open := collector.Percentile(w.Resp, bounds, 0.95); p > 0 {
		s.P95Millis, s.P95AtLeast = ptr(p*1000), open
	}
	if total := w.SharedBlksHit + w.SharedBlksRead; total > 0 {
		s.CacheHitRatio = ptr(float64(w.SharedBlksHit) / float64(total))
	}
	return s
}

// ratio compares the 95th percentiles when both are bounded, else the
// means. Histogram ranges are coarse (about 2.8x apart by default), so a
// p95 ratio of 1 does not prove nothing changed; the mean then decides.
func ratio(before, after Side) (float64, string) {
	if before.P95Millis != nil && after.P95Millis != nil && !before.P95AtLeast && !after.P95AtLeast {
		if r := *after.P95Millis / *before.P95Millis; r != 1 {
			return r, "p95"
		}
	}
	if before.MeanMillis > 0 {
		return after.MeanMillis / before.MeanMillis, "mean"
	}
	return 0, ""
}

// cause names the likeliest reason for a regression, checking what
// pg_stat_monitor can show in order of how directly it explains it.
func cause(q Query, row collector.ComparisonRow, o Options, windows bool) string {
	switch {
	case q.PlanChanged:
		return planCause(q)
	case q.Before.RowsPerCall > 0 && q.After.RowsPerCall >= o.Factor*q.Before.RowsPerCall:
		return fmt.Sprintf("Rows per call rose from %s to %s with the same plan: the query matches more data, or runs with different parameters.",
			num(q.Before.RowsPerCall), num(q.After.RowsPerCall))
	case q.After.ReadsPerCall >= 1 && q.After.ReadsPerCall >= o.Factor*q.Before.ReadsPerCall &&
		q.Before.CacheHitRatio != nil && q.After.CacheHitRatio != nil && *q.Before.CacheHitRatio-*q.After.CacheHitRatio >= 0.05:
		return fmt.Sprintf("Cache hit ratio fell from %s to %s, with %s blocks read from disk per call instead of %s: the working set no longer fits in shared_buffers, or it was evicted.",
			pct(*q.Before.CacheHitRatio), pct(*q.After.CacheHitRatio), num(q.After.ReadsPerCall), num(q.Before.ReadsPerCall))
	case windows && row.After.Calls >= int64(o.Factor*float64(row.Before.Calls)):
		return fmt.Sprintf("Calls rose %s with the same plan and rows: contention under load is likely; check lock waits and wait events (activity and wait_sampling modules).",
			times(float64(row.After.Calls)/float64(row.Before.Calls)))
	}
	if q.Before.Plan == "" || q.After.Plan == "" {
		// pg_stat_monitor did not capture this query's plan (plan capture
		// off, or a statement it records no plan for), so a plan change
		// cannot be ruled out.
		return "No row or cache change seen, and no captured plan to compare: run EXPLAIN on the query, " +
			"then check lock waits and wait events (activity and wait_sampling modules)."
	}
	return "Same plan, rows and cache use: check lock waits and wait events (activity and wait_sampling modules), and the server's CPU and I/O."
}

func planCause(q Query) string {
	at := ""
	if q.PlanChangedAt != nil {
		at = " at " + q.PlanChangedAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	if q.Before.Plan != "" && q.After.Plan != "" {
		return fmt.Sprintf("The plan changed%s, from %q to %q.", at, q.Before.Plan, q.After.Plan)
	}
	return fmt.Sprintf("The plan changed%s.", at)
}

func ptr[T any](v T) *T { return &v }

// num formats a per-call value with sensible precision.
func num(v float64) string {
	switch {
	case v >= 100:
		return strconv.FormatFloat(math.Round(v), 'f', 0, 64)
	case v >= 10:
		return strconv.FormatFloat(v, 'f', 1, 64)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

func pct(v float64) string { return strconv.FormatFloat(v*100, 'f', 1, 64) + "%" }

func times(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) + "x" }
