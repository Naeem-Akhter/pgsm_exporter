package advisor

// IndexCheck is the index advisor's answer for one query.
type IndexCheck struct {
	Reason string
	DDL    string // "" when no index helps enough
}

// CheckSeqScans replaces the general advice of query.seq_scan findings
// with what check, the index advisor, found for the query. A finding that
// no index helps becomes info: there is nothing to fix. check returns
// false when it has no answer, which leaves the finding as it is.
func (r *Report) CheckSeqScans(check func(queryid string) (IndexCheck, bool)) {
	type answer struct {
		IndexCheck
		ok bool
	}
	seen := map[string]answer{}
	for i := range r.Findings {
		f := &r.Findings[i]
		if f.Advisor != "query.seq_scan" {
			continue
		}
		a, done := seen[f.QueryID]
		if !done {
			a.IndexCheck, a.ok = check(f.QueryID)
			seen[f.QueryID] = a
		}
		switch {
		case !a.ok:
		case a.DDL == "":
			f.Severity = Info
			f.Advice = a.Reason
		default:
			f.Advice = a.Reason + " Consider `" + a.DDL + "`. These are the planner's estimates: test with EXPLAIN (ANALYZE, BUFFERS) first, and weigh the cost to writes."
		}
	}
	r.AddFindings(nil) // sort again
}
