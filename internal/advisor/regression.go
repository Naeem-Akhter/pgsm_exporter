package advisor

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/compare"
)

// regressionTop is how many regressed queries become findings.
const regressionTop = 5

// RegressionFindings turns the regressed queries of a comparison into
// query.regression findings, costliest first.
func RegressionFindings(r compare.Result) []Finding {
	var out []Finding
	baseline := "the same window a day earlier"
	switch {
	case r.Mode == "values":
		baseline = fmt.Sprintf("%s %q", r.By, r.Before.Value)
	case r.Before.From != nil && r.After.From != nil:
		baseline = "the same window " + r.After.From.Sub(*r.Before.From).String() + " earlier"
	}
	for _, q := range r.Queries {
		if q.Status != compare.Regressed || len(out) == regressionTop {
			continue
		}
		of := "mean latency"
		if q.RatioOf == "p95" {
			of = "95th percentile latency"
		}
		f := Finding{
			Advisor: "query.regression", Severity: Warning,
			Title: fmt.Sprintf("Query %s is %sx slower than in %s", q.QueryID, strconv.FormatFloat(q.Ratio, 'f', 1, 64), baseline),
			Detail: fmt.Sprintf("Its %s rose %sx over %d calls, costing %s of extra execution time. %s",
				of, strconv.FormatFloat(q.Ratio, 'f', 1, 64), q.After.Calls, seconds(q.ExtraTimeSeconds*1000), q.Cause),
			Advice:  "See /api/v1/compare (or the compare_windows tool) for both windows, and /api/v1/queries/" + q.QueryID + " for the SQL and plan.",
			QueryID: q.QueryID, Datname: q.Datname, Username: q.Username,
		}
		out = append(out, f)
	}
	return out
}

// AddFindings adds findings to the report, keeping it sorted by
// severity.
func (r *Report) AddFindings(fs []Finding) {
	r.Findings = append(r.Findings, fs...)
	slices.SortStableFunc(r.Findings, func(a, b Finding) int {
		if c := cmp.Compare(a.Severity.rank(), b.Severity.rank()); c != 0 {
			return c
		}
		return cmp.Compare(a.Advisor, b.Advisor)
	})
}
