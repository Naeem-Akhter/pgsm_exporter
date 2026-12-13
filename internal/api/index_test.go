package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/indexadvisor"
)

// fakeIndexes answers by queryid: 1 has an index, 2 cannot be planned,
// and any other finds the server unusable.
type fakeIndexes struct{}

func (fakeIndexes) Suggest(_ context.Context, q collector.QueryInfo) (indexadvisor.Result, error) {
	switch q.QueryID {
	case 1:
		return indexadvisor.Result{QueryID: "1", Status: indexadvisor.Suggested, Reason: "Cheaper.",
			Index: &indexadvisor.Index{DDL: "CREATE INDEX CONCURRENTLY ON t (a)"}}, nil
	case 2:
		return indexadvisor.Result{}, indexadvisor.QueryError{}
	}
	return indexadvisor.Result{}, indexadvisor.UnavailableError{}
}

func TestSuggestIndex(t *testing.T) {
	q := NewQueries(&fakeLookup{infos: map[int64]collector.QueryInfo{1: {QueryID: 1}, 2: {QueryID: 2}, 3: {QueryID: 3}}},
		fakeTracker{}, time.Second, quiet)
	q.SetTarget("orders")
	h := New(q)
	if code, body := get(t, h, "/api/v1/queries/1/index"); code != 404 || !strings.Contains(body, "--advisor.index-dsn") {
		t.Errorf("advisor off: %d %s", code, body)
	}

	q.SetIndexAdvisor(fakeIndexes{})
	for _, tc := range []struct {
		id   string
		code int
		want string
	}{
		{"1", 200, `"ddl":"CREATE INDEX CONCURRENTLY ON t (a)"`},
		{"1", 200, `"target":"orders"`},
		{"2", 422, `"error"`},
		{"3", 503, `"error"`},
		{"7", 404, "not in pg_stat_monitor"},
		{"x", 400, "64-bit"},
	} {
		if code, body := get(t, h, "/api/v1/queries/"+tc.id+"/index"); code != tc.code || !strings.Contains(body, tc.want) {
			t.Errorf("queryid %s: %d %s, want %d with %s", tc.id, code, body, tc.code, tc.want)
		}
	}
}
