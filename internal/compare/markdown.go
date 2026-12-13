package compare

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Markdown renders the result for a person or an AI assistant.
func (r Result) Markdown() string {
	var b strings.Builder
	on := ""
	if r.Target != "" {
		on = " on " + r.Target
	}
	if r.Mode == "values" {
		fmt.Fprintf(&b, "## Queries%s in %s %q compared with %q\n\n", on, r.By, r.After.Value, r.Before.Value)
	} else {
		fmt.Fprintf(&b, "## Queries%s in %s compared with %s\n\n", on, span(r.After), span(r.Before))
	}
	fmt.Fprintf(&b, "%d regressed, %d new, %d improved, %d gone (at least %d calls per window, a change of %sx or more).\n\n",
		r.Counts.Regressed, r.Counts.New, r.Counts.Improved, r.Counts.Gone, r.Thresholds.MinCalls,
		strconv.FormatFloat(r.Thresholds.Factor, 'f', -1, 64))
	for _, n := range r.Notes {
		fmt.Fprintf(&b, "> %s\n\n", n)
	}
	if len(r.Queries) == 0 {
		b.WriteString("No query changed enough to report.\n")
		return b.String()
	}
	b.WriteString("| Status | queryid | Database | Calls before → after | Latency before → after | Extra time | Cause |\n")
	b.WriteString("|---|---|---|---|---|---|---|\n")
	for _, q := range r.Queries {
		fmt.Fprintf(&b, "| %s | %s | %s | %d → %d | %s → %s | %s | %s |\n",
			q.Status, q.QueryID, q.Datname, q.Before.Calls, q.After.Calls,
			latency(q.Before, q.RatioOf), latency(q.After, q.RatioOf), extra(q.ExtraTimeSeconds), cell(q.Cause))
	}
	b.WriteString("\nThe SQL behind a queryid: /api/v1/queries/{queryid}, or the get_query tool.\n")
	return b.String()
}

func span(w Window) string {
	if w.From == nil || w.To == nil {
		return "?"
	}
	const f = "2006-01-02 15:04"
	return w.From.UTC().Format(f) + " to " + w.To.UTC().Format("15:04") + " UTC"
}

func latency(s Side, of string) string {
	if s.Calls == 0 {
		return "-"
	}
	if of == "p95" && s.P95Millis != nil {
		return "p95 " + ms(*s.P95Millis)
	}
	return "mean " + ms(s.MeanMillis)
}

func ms(v float64) string {
	return (time.Duration(v * float64(time.Millisecond))).Round(10 * time.Microsecond).String()
}

func extra(sec float64) string {
	if sec == 0 {
		return "-"
	}
	sign := "+"
	if sec < 0 {
		sign, sec = "-", -sec
	}
	return sign + (time.Duration(sec * float64(time.Second))).Round(time.Millisecond).String()
}

// cell keeps a value from breaking the table.
func cell(s string) string { return strings.ReplaceAll(s, "|", `\|`) }
