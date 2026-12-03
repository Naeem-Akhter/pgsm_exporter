// Package advisor turns the exporter's state into findings a person can
// act on, and into a snapshot report of the database's query workload.
//
// Advisors are deterministic rules with documented thresholds. They read a
// collector.Snapshot, plus the newest plan of a few top queries; they never
// run SQL of their own beyond those plan lookups.
package advisor

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// Severity orders findings: critical first.
type Severity string

// Severities.
const (
	Critical Severity = "critical"
	Warning  Severity = "warning"
	Info     Severity = "info"
)

func (s Severity) rank() int {
	switch s {
	case Critical:
		return 0
	case Warning:
		return 1
	}
	return 2
}

// Finding is one advisor's conclusion.
type Finding struct {
	Advisor  string   `json:"advisor" jsonschema:"rule that produced the finding, e.g. query.seq_scan"`
	Severity Severity `json:"severity" jsonschema:"critical, warning or info"`
	Title    string   `json:"title"`
	Detail   string   `json:"detail" jsonschema:"the evidence, with numbers"`
	Advice   string   `json:"advice" jsonschema:"what to check or change"`
	QueryID  string   `json:"queryid,omitempty" jsonschema:"the query the finding is about, if any"`
	Datname  string   `json:"datname,omitempty"`
	Username string   `json:"username,omitempty"`
}

// Thresholds. They are deliberately conservative: a finding should be
// worth a person's time.
const (
	// query.dominant: one query takes at least this share of the tracked
	// execution time, out of at least dominantTotalFloor.
	dominantShare      = 0.5
	dominantTotalFloor = 60 * time.Second

	// query.cache_misses: at least this share of the query's shared block
	// accesses missed shared_buffers, and at least this many blocks (8 kB
	// each) were read.
	missShare    = 0.2
	missMinBlock = 10_000

	// query.slow_tail: the 99th percentile is at least tailFactor times
	// the mean and at least tailFloor, over at least tailMinCalls calls.
	tailFactor   = 10
	tailFloor    = 100 * time.Millisecond
	tailMinCalls = 100

	// query.errors: at least this share of executions failed, and at
	// least errMin of them.
	errShare = 0.01
	errMin   = 10

	// query.plan_unstable: at least this many plan changes, or distinct
	// plans.
	unstableMin = 3

	// query.seq_scan: look at the plans of this many top queries, with a
	// mean of at least seqMeanFloor over at least seqMinCalls calls. Each
	// is one indexed lookup in pg_stat_monitor.
	seqTop       = 10
	seqMeanFloor = 5 * time.Millisecond
	seqMinCalls  = 10
)

// PlanSource looks up the newest plan of a query; api.Queries implements
// it, with its cache.
type PlanSource interface {
	Get(ctx context.Context, id int64) (info collector.QueryInfo, cached bool, err error)
}

// Advise returns the findings for s, most severe first. plans may be nil,
// which skips the advisors that need plan text.
func Advise(ctx context.Context, s collector.Snapshot, plans PlanSource) []Finding {
	var out []Finding
	add := func(f Finding) { out = append(out, f) }

	if s.Version == "" {
		add(Finding{Advisor: "exporter.no_data", Severity: Info,
			Title:  "No pg_stat_monitor data yet",
			Detail: "The exporter has not scraped pg_stat_monitor successfully yet, or the extension is not installed in the connected database.",
			Advice: "Check pg_up and pg_stat_monitor_installed, and that Prometheus scrapes the exporter.",
		})
		return out
	}

	settingsAdvice(s, add)
	for _, q := range s.Queries {
		queryAdvice(s, q, add)
	}
	if plans != nil && s.Settings.PlanCapture {
		seqScanAdvice(ctx, s, plans, add)
	}

	slices.SortStableFunc(out, func(a, b Finding) int {
		if c := cmp.Compare(a.Severity.rank(), b.Severity.rank()); c != 0 {
			return c
		}
		return cmp.Compare(a.Advisor, b.Advisor)
	})
	return out
}

func settingsAdvice(s collector.Snapshot, add func(Finding)) {
	if s.MissedBuckets > 0 {
		retention := time.Duration(s.Settings.MaxBuckets) * s.Settings.Duration
		add(Finding{Advisor: "exporter.missed_buckets", Severity: Warning,
			Title: "Statistics were lost between scrapes",
			Detail: fmt.Sprintf("pg_stat_monitor overwrote %d bucket(s) before the exporter read them. It keeps %d buckets of %s, so it retains %s.",
				s.MissedBuckets, s.Settings.MaxBuckets, s.Settings.Duration, retention),
			Advice: fmt.Sprintf("Scrape more often than every %s, or raise pg_stat_monitor.pgsm_max_buckets; check for long scrape gaps (exporter restarts, Prometheus outages).", retention),
		})
	}
	if !s.Settings.NormalizedQuery {
		add(Finding{Advisor: "settings.normalized_query", Severity: Info,
			Title:  "Query text keeps literal values",
			Detail: "pg_stat_monitor.pgsm_normalized_query is off, so the stored query text contains the application's values (which may be personal data), shown by the query API, MCP and this report.",
			Advice: "Set pg_stat_monitor.pgsm_normalized_query = on so values appear as $1, $2. Plan text keeps constants either way.",
		})
	}
	if !s.Settings.PlanCapture {
		add(Finding{Advisor: "settings.plan_capture", Severity: Info,
			Title:  "Plans are not captured",
			Detail: "pg_stat_monitor.pgsm_enable_query_plan is off, so plan-change detection and the sequential-scan advisor have no data.",
			Advice: "Consider pg_stat_monitor.pgsm_enable_query_plan = on. With literal-value workloads it fills pg_stat_monitor's memory; parameterized statements keep it bounded (see the Benchmarks page).",
		})
	}
	if len(s.Queries) > 1 && s.TotalExecTimeMillis >= float64(dominantTotalFloor.Milliseconds()) {
		q := s.Queries[0]
		if share := q.ExecTimeMillis / s.TotalExecTimeMillis; share >= dominantShare {
			add(withQuery(q, Finding{Advisor: "query.dominant", Severity: Info,
				Title: "One query takes most of the database time",
				Detail: fmt.Sprintf("This query took %.0f%% (%s) of the execution time of all %d tracked queries.",
					share*100, seconds(q.ExecTimeMillis), s.Tracked),
				Advice: "Tuning this one query has the largest effect: look at its plan (get_query) and call rate.",
			}))
		}
	}
}

func queryAdvice(s collector.Snapshot, q collector.QuerySnapshot, add func(Finding)) {
	if total := q.SharedBlksHit + q.SharedBlksRead; total > 0 && q.SharedBlksRead >= missMinBlock {
		if share := float64(q.SharedBlksRead) / float64(total); share >= missShare {
			add(withQuery(q, Finding{Advisor: "query.cache_misses", Severity: Warning,
				Title: "Query reads much of its data from outside shared_buffers",
				Detail: fmt.Sprintf("%.0f%% of its shared block accesses missed shared_buffers: %d blocks (%s) read over %d calls.",
					share*100, q.SharedBlksRead, bytes(q.SharedBlksRead*8192), q.Calls),
				Advice: "Check whether it scans more than it returns (an index may help), or whether shared_buffers is small for the working set.",
			}))
		}
	}

	if q.Calls >= tailMinCalls {
		mean := q.ExecTimeMillis / float64(q.Calls)
		if p99, open := percentile(q.Resp, s.Bounds, 0.99); p99 > 0 &&
			p99*1000 >= tailFactor*mean && p99 >= tailFloor.Seconds() {
			at := "at most"
			if open {
				at = "over"
			}
			add(withQuery(q, Finding{Advisor: "query.slow_tail", Severity: Warning,
				Title: "Some executions are far slower than the mean",
				Detail: fmt.Sprintf("Mean %s per call, but 1%% of %d calls took %s %s (from pg_stat_monitor's latency histogram).",
					millis(mean), q.Calls, at, millis(p99*1000)),
				Advice: "Look for lock waits (activity and wait_sampling modules), parameter values that need a different plan, or cold caches.",
			}))
		}
	}

	var failed int64
	var codes []string
	for code, n := range q.Errors {
		failed += n
		codes = append(codes, code)
	}
	// pg_stat_monitor counts failed executions in calls too.
	if failed >= errMin && q.Calls > 0 {
		if share := min(float64(failed)/float64(q.Calls), 1); share >= errShare {
			slices.SortFunc(codes, func(a, b string) int { return cmp.Compare(q.Errors[b], q.Errors[a]) })
			var parts []string
			for _, c := range codes {
				parts = append(parts, fmt.Sprintf("%s × %d", c, q.Errors[c]))
			}
			add(withQuery(q, Finding{Advisor: "query.errors", Severity: Warning,
				Title: "Query fails often",
				Detail: fmt.Sprintf("%d failed executions (%.1f%%), by SQLSTATE: %s.",
					failed, share*100, strings.Join(parts, ", ")),
				Advice: "Look up the SQLSTATEs (40P01 deadlock, 57014 statement timeout, 23505 unique violation, ...) and the application's retry logic.",
			}))
		}
	}

	if q.PlanChanges >= unstableMin || q.PlanShapes >= unstableMin {
		add(withQuery(q, Finding{Advisor: "query.plan_unstable", Severity: Warning,
			Title: "Query switches between plans",
			Detail: fmt.Sprintf("Its most-used plan changed %d time(s), and %d distinct plans were seen (constants ignored).",
				q.PlanChanges, q.PlanShapes),
			Advice: "Check that statistics are fresh (ANALYZE, autovacuum), whether different parameter values need different plans, and plan_cache_mode for prepared statements.",
		}))
	}
}

// seqScan matches a sequential scan node in EXPLAIN text.
var seqScan = regexp.MustCompile(`Seq Scan on (\S+)`)

func seqScanAdvice(ctx context.Context, s collector.Snapshot, plans PlanSource, add func(Finding)) {
	looked := 0
	for _, q := range s.Queries {
		if looked == seqTop {
			break
		}
		if q.Calls < seqMinCalls || q.ExecTimeMillis/float64(q.Calls) < float64(seqMeanFloor.Milliseconds()) {
			continue
		}
		looked++
		info, _, err := plans.Get(ctx, q.QueryID)
		if err != nil || info.Plan == "" {
			continue // dropped by pg_stat_monitor, or not captured
		}
		for _, scan := range filteredSeqScans(info.Plan) {
			add(withQuery(q, Finding{Advisor: "query.seq_scan", Severity: Warning,
				Title: "Frequent query filters a table with a sequential scan",
				Detail: fmt.Sprintf("Mean %s over %d calls; its plan reads all of %s and keeps rows matching %s.",
					millis(q.ExecTimeMillis/float64(q.Calls)), q.Calls, scan.table, scan.filter),
				Advice: "An index on the filtered columns may help, if the filter keeps a small share of the rows. Check with EXPLAIN (ANALYZE, BUFFERS).",
			}))
		}
	}
}

type scanFilter struct{ table, filter string }

// filteredSeqScans finds "Seq Scan on t" nodes that have a "Filter:" line
// among their own details (before the next "->" child node). Constants in
// the filter are replaced with "?".
func filteredSeqScans(plan string) []scanFilter {
	var out []scanFilter
	lines := strings.Split(plan, "\n")
	for i, line := range lines {
		m := seqScan.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, next := range lines[i+1:] {
			t := strings.TrimSpace(next)
			if strings.HasPrefix(t, "->") || seqScan.MatchString(t) {
				break
			}
			if f, ok := strings.CutPrefix(t, "Filter: "); ok {
				out = append(out, scanFilter{m[1], collector.StripConstants(f)})
				break
			}
		}
	}
	return out
}

// percentile returns the upper bound, in seconds, of the histogram range
// that holds the p-th quantile of resp. open is true when that is the
// last, open-ended range: the value is then its lower bound. It returns 0
// for an empty or mismatched histogram.
func percentile(resp []int64, bounds []float64, p float64) (sec float64, open bool) {
	if len(resp) == 0 || len(resp) != len(bounds) {
		return 0, false
	}
	var total int64
	for _, n := range resp {
		total += n
	}
	if total == 0 {
		return 0, false
	}
	want := int64(math.Ceil(p * float64(total)))
	var cum int64
	for i, n := range resp {
		cum += n
		if cum >= want {
			if math.IsInf(bounds[i], 1) {
				if i == 0 {
					return 0, false
				}
				return bounds[i-1], true
			}
			return bounds[i], false
		}
	}
	return 0, false
}

func withQuery(q collector.QuerySnapshot, f Finding) Finding {
	f.QueryID = strconv.FormatInt(q.QueryID, 10)
	f.Datname = q.Datname
	f.Username = q.Username
	return f
}

func millis(ms float64) string {
	switch {
	case ms >= 1000:
		return fmt.Sprintf("%.2f s", ms/1000)
	case ms >= 10:
		return fmt.Sprintf("%.0f ms", ms)
	}
	return fmt.Sprintf("%.2f ms", ms)
}

// seconds formats a longer span: milliseconds below a second, one
// decimal below a minute, whole seconds above.
func seconds(ms float64) string {
	switch {
	case ms < 1000:
		return millis(ms)
	case ms < 60_000:
		return fmt.Sprintf("%.1f s", ms/1000)
	}
	return (time.Duration(ms) * time.Millisecond).Round(time.Second).String()
}

func bytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
