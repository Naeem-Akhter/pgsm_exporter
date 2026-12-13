package advisor

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// ReportTop is how many queries the report lists.
const ReportTop = 10

// Scope is how many top queries the advisors examine; pass it to
// collector.Collector.Snapshot.
const Scope = 50

// Report is a point-in-time summary of the query workload with the
// advisors' findings: something to attach to a ticket or hand to an
// assistant.
type Report struct {
	// Target is the server's name with --config.targets.
	Target          string           `json:"target,omitempty" jsonschema:"the PostgreSQL server the report is about, when the exporter watches several"`
	GeneratedAt     time.Time        `json:"generated_at"`
	Version         string           `json:"pg_stat_monitor_version"`
	Settings        Settings         `json:"settings"`
	Summary         Summary          `json:"summary"`
	Findings        []Finding        `json:"findings"`
	TopQueries      []QueryRow       `json:"top_queries"`
	ErrorsBySQLCode map[string]int64 `json:"errors_by_sqlcode" jsonschema:"failed executions of all queries since the exporter started"`
}

// Settings are the pg_stat_monitor settings that shape the data.
type Settings struct {
	BucketSeconds   float64 `json:"bucket_seconds"`
	MaxBuckets      int     `json:"max_buckets"`
	PlanCapture     bool    `json:"plan_capture"`
	CommentsCapture bool    `json:"comments_capture"`
	NormalizedQuery bool    `json:"normalized_query"`
}

// Summary totals every tracked query.
type Summary struct {
	TrackedQueries       int       `json:"tracked_queries"`
	TotalCalls           int64     `json:"total_calls"`
	TotalExecTimeSeconds float64   `json:"total_exec_time_seconds"`
	LastBucket           time.Time `json:"last_bucket" jsonschema:"start of the newest pg_stat_monitor bucket included"`
	MissedBuckets        int64     `json:"missed_buckets"`
}

// QueryRow is one top query.
type QueryRow struct {
	QueryID         string  `json:"queryid"`
	Datname         string  `json:"datname"`
	Username        string  `json:"username"`
	Calls           int64   `json:"calls"`
	ExecTimeSeconds float64 `json:"exec_time_seconds"`
	Share           float64 `json:"share" jsonschema:"fraction of the execution time of all tracked queries"`
	MeanMillis      float64 `json:"mean_ms"`
	// P99Millis is the upper bound of the histogram range holding the
	// 99th percentile; 0 when unknown.
	P99Millis     float64  `json:"p99_ms,omitempty" jsonschema:"upper bound of the latency histogram range holding the 99th percentile"`
	CacheHitRatio *float64 `json:"cache_hit_ratio,omitempty" jsonschema:"shared_blks_hit / (hit + read); absent without block accesses"`
	RowsPerCall   float64  `json:"rows_per_call"`
	PlanChanges   int64    `json:"plan_changes"`
	Errors        int64    `json:"errors"`
}

// Build returns the report for s, with findings from Advise.
func Build(ctx context.Context, s collector.Snapshot, plans PlanSource, now time.Time) Report {
	r := Report{
		GeneratedAt: now.UTC(),
		Version:     s.Version,
		Settings: Settings{
			BucketSeconds: s.Settings.Duration.Seconds(), MaxBuckets: s.Settings.MaxBuckets,
			PlanCapture: s.Settings.PlanCapture, CommentsCapture: s.Settings.CommentsCapture,
			NormalizedQuery: s.Settings.NormalizedQuery,
		},
		Summary: Summary{
			TrackedQueries: s.Tracked, TotalCalls: s.TotalCalls,
			TotalExecTimeSeconds: s.TotalExecTimeMillis / 1000,
			LastBucket:           s.LastBucket.UTC(), MissedBuckets: s.MissedBuckets,
		},
		Findings:        Advise(ctx, s, plans),
		TopQueries:      []QueryRow{},
		ErrorsBySQLCode: s.ErrorsBySQLCode,
	}
	if r.Findings == nil {
		r.Findings = []Finding{}
	}
	if r.ErrorsBySQLCode == nil {
		r.ErrorsBySQLCode = map[string]int64{}
	}
	for i, q := range s.Queries {
		if i == ReportTop {
			break
		}
		row := QueryRow{
			QueryID: strconv.FormatInt(q.QueryID, 10), Datname: q.Datname, Username: q.Username,
			Calls: q.Calls, ExecTimeSeconds: q.ExecTimeMillis / 1000, PlanChanges: q.PlanChanges,
		}
		if s.TotalExecTimeMillis > 0 {
			row.Share = q.ExecTimeMillis / s.TotalExecTimeMillis
		}
		if q.Calls > 0 {
			row.MeanMillis = q.ExecTimeMillis / float64(q.Calls)
			row.RowsPerCall = float64(q.Rows) / float64(q.Calls)
		}
		if p99, _ := percentile(q.Resp, s.Bounds, 0.99); p99 > 0 {
			row.P99Millis = p99 * 1000
		}
		if total := q.SharedBlksHit + q.SharedBlksRead; total > 0 {
			ratio := float64(q.SharedBlksHit) / float64(total)
			row.CacheHitRatio = &ratio
		}
		for _, n := range q.Errors {
			row.Errors += n
		}
		r.TopQueries = append(r.TopQueries, row)
	}
	return r
}

// Markdown renders the report for a ticket, a chat or a terminal.
func (r Report) Markdown() string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }

	p("# pg_stat_monitor snapshot report")
	if r.Target != "" {
		p(": %s", r.Target)
	}
	p("\n\n")
	p("Generated %s by pgsm_exporter. pg_stat_monitor %s; ", r.GeneratedAt.Format(time.RFC3339), orNone(r.Version))
	p("buckets of %gs × %d; plan capture %s, comment capture %s, normalized query text %s.\n\n",
		r.Settings.BucketSeconds, r.Settings.MaxBuckets,
		onOff(r.Settings.PlanCapture), onOff(r.Settings.CommentsCapture), onOff(r.Settings.NormalizedQuery))
	p("Totals since the exporter started tracking each query: %d queries, %d calls, %s of execution time",
		r.Summary.TrackedQueries, r.Summary.TotalCalls, seconds(r.Summary.TotalExecTimeSeconds*1000))
	if !r.Summary.LastBucket.IsZero() {
		p(", up to the bucket starting %s", r.Summary.LastBucket.Format(time.RFC3339))
	}
	p(".\n\n")

	p("## Findings\n\n")
	if len(r.Findings) == 0 {
		p("None.\n\n")
	}
	for _, f := range r.Findings {
		p("### %s: %s\n\n", strings.ToUpper(string(f.Severity)), f.Title)
		if f.QueryID != "" {
			p("Query `%s` (database `%s`, user `%s`). ", f.QueryID, f.Datname, f.Username)
		}
		p("%s\n\n**Advice:** %s\n\n_Advisor: %s_\n\n", f.Detail, f.Advice, f.Advisor)
	}

	p("## Top queries\n\n")
	if len(r.TopQueries) == 0 {
		p("None tracked yet.\n\n")
	} else {
		p("| queryid | database | user | calls | time | share | mean | p99 ≤ | cache hit | rows/call | plan changes | errors |\n")
		p("|---|---|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|\n")
		for _, q := range r.TopQueries {
			p99, hit := "", ""
			if q.P99Millis > 0 {
				p99 = millis(q.P99Millis)
			}
			if q.CacheHitRatio != nil {
				hit = fmt.Sprintf("%.1f%%", *q.CacheHitRatio*100)
			}
			p("| `%s` | %s | %s | %d | %s | %.1f%% | %s | %s | %s | %.1f | %d | %d |\n",
				q.QueryID, q.Datname, q.Username, q.Calls, seconds(q.ExecTimeSeconds*1000), q.Share*100,
				millis(q.MeanMillis), p99, hit, q.RowsPerCall, q.PlanChanges, q.Errors)
		}
		p("\nThe SQL behind a queryid: `/api/v1/queries/<queryid>`.\n\n")
	}

	if len(r.ErrorsBySQLCode) > 0 {
		p("## Errors by SQLSTATE\n\n| SQLSTATE | failed executions |\n|---|--:|\n")
		codes := slices.Collect(maps.Keys(r.ErrorsBySQLCode))
		slices.SortFunc(codes, func(a, b string) int {
			if c := cmp.Compare(r.ErrorsBySQLCode[b], r.ErrorsBySQLCode[a]); c != 0 {
				return c
			}
			return cmp.Compare(a, b)
		})
		for _, c := range codes {
			p("| %s | %d |\n", c, r.ErrorsBySQLCode[c])
		}
		p("\n")
	}
	return b.String()
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func orNone(s string) string {
	if s == "" {
		return "(not seen)"
	}
	return s
}
