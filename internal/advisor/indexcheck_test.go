package advisor

import (
	"strings"
	"testing"
)

func TestCheckSeqScans(t *testing.T) {
	scan := func(id string) Finding {
		return Finding{Advisor: "query.seq_scan", Severity: Warning, QueryID: id, Advice: "general"}
	}
	r := Report{Findings: []Finding{scan("none"), scan("helps"), scan("helps"), scan("unknown"),
		{Advisor: "query.errors", Severity: Warning, QueryID: "helps", Advice: "other"}}}
	asked := map[string]int{}
	r.CheckSeqScans(func(id string) (IndexCheck, bool) {
		asked[id]++
		switch id {
		case "helps":
			return IndexCheck{Reason: "Cheaper.", DDL: "CREATE INDEX x"}, true
		case "none":
			return IndexCheck{Reason: "No gain."}, true
		}
		return IndexCheck{}, false
	})
	for id, n := range asked {
		if n != 1 {
			t.Errorf("%s was checked %d times", id, n)
		}
	}
	last := r.Findings[len(r.Findings)-1]
	if last.QueryID != "none" || last.Severity != Info || last.Advice != "No gain." {
		t.Errorf("finding no index helps: %+v, want info and last", last)
	}
	for _, f := range r.Findings[:len(r.Findings)-1] {
		want := map[string]string{"helps": "CREATE INDEX x", "unknown": "general"}[f.QueryID]
		if f.Advisor == "query.errors" {
			want = "other"
		}
		if f.Severity != Warning || !strings.Contains(f.Advice, want) {
			t.Errorf("%+v, want a warning with %q", f, want)
		}
	}
}
