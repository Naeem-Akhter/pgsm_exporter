package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/api"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/indexadvisor"
)

type fakeIndexes struct{}

func (fakeIndexes) Suggest(_ context.Context, q collector.QueryInfo) (indexadvisor.Result, error) {
	return indexadvisor.Result{QueryID: "1", Datname: q.Databases[0], Status: indexadvisor.Suggested, Tried: []indexadvisor.Candidate{},
		Index: &indexadvisor.Index{Table: "t", Columns: []string{"a"}, DDL: "CREATE INDEX CONCURRENTLY ON t (a)"}}, nil
}

// TestSuggestIndexTool: the tool exists only when the advisor is
// configured (TestToolsAreReadOnly has the list without it), and a target
// without it says how to turn it on.
func TestSuggestIndexTool(t *testing.T) {
	q := api.NewQueries(&fakeLookup{infos: map[int64]collector.QueryInfo{1: {QueryID: 1, Databases: []string{"app"}}}}, tracked, time.Second, quiet)
	q.SetTarget("orders")
	q.SetIndexAdvisor(fakeIndexes{})
	cs := connect(t, []Target{{Name: "orders", Queries: q}, named("billing", tracked)})

	if got := call(t, cs, "suggest_index", map[string]any{"target": "orders", "queryid": "1"}); !strings.Contains(got, `"ddl":"CREATE INDEX CONCURRENTLY ON t (a)"`) {
		t.Errorf("got %s", got)
	}
	if got := call(t, cs, "suggest_index", map[string]any{"target": "billing", "queryid": "1"}); got != "error: "+api.ErrIndexAdvisorDisabled.Error() {
		t.Errorf("target without the advisor: %s", got)
	}
}
