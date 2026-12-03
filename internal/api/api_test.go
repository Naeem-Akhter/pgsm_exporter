package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// fakeLookup answers from a map; err, when set, fails every lookup.
type fakeLookup struct {
	infos map[int64]collector.QueryInfo
	err   error
}

func (f *fakeLookup) QueryInfo(_ context.Context, id int64) (collector.QueryInfo, bool, error) {
	if f.err != nil {
		return collector.QueryInfo{}, false, f.err
	}
	info, ok := f.infos[id]
	return info, ok, nil
}

type fakeTracker []collector.TrackedQuery

// Snapshot returns a pg_stat_monitor 2.4.1 snapshot with the default
// settings, normalization on, and no queries.
func (f fakeTracker) Snapshot(int) collector.Snapshot {
	return collector.Snapshot{Version: "2.4.1",
		Settings:        collector.BucketConfig{Duration: time.Minute, MaxBuckets: 10, NormalizedQuery: true},
		ErrorsBySQLCode: map[string]int64{"57014": 2}}
}

func (f fakeTracker) TopQueries(n int) []collector.TrackedQuery {
	if n < len(f) {
		return f[:n]
	}
	return f
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("%s: Content-Type %q, want application/json", path, ct)
	}
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestQuery(t *testing.T) {
	seen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	lookup := &fakeLookup{infos: map[int64]collector.QueryInfo{
		// Above 2^53: must survive as a string.
		-9007199254740993: {QueryID: -9007199254740993, Query: "SELECT 1", Command: "SELECT",
			Databases: []string{"app"}, Users: []string{"alice"}, LastSeen: seen},
	}}
	h := New(NewQueries(lookup, fakeTracker{}, time.Second, quiet))

	tests := []struct {
		name, path string
		code       int
		body       string
	}{
		{"found", "/api/v1/queries/-9007199254740993", 200,
			`{"queryid":"-9007199254740993","query":"SELECT 1","command":"SELECT","relations":[],"databases":["app"],"users":["alice"],"applications":[],"last_seen":"2026-12-01T10:00:00Z","cached":false}`},
		{"not found", "/api/v1/queries/7", 404,
			`{"error":"queryid not in pg_stat_monitor's retained buckets (pgsm_max_buckets x pgsm_bucket_time) and not looked up before"}`},
		{"bad id", "/api/v1/queries/abc", 400, `{"error":"queryid must be a 64-bit integer"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, body := get(t, h, tt.path)
			if code != tt.code || body != tt.body {
				t.Errorf("GET %s = %d %s\nwant %d %s", tt.path, code, body, tt.code, tt.body)
			}
		})
	}

	// Once pg_stat_monitor drops the query, or the database is down, the
	// earlier answer is served from the cache.
	delete(lookup.infos, -9007199254740993)
	if code, body := get(t, h, "/api/v1/queries/-9007199254740993"); code != 200 || !strings.Contains(body, `"cached":true`) {
		t.Errorf("after the query left pg_stat_monitor: %d %s, want 200 and cached", code, body)
	}
	lookup.err = errors.New("connection refused")
	if code, _ := get(t, h, "/api/v1/queries/-9007199254740993"); code != 200 {
		t.Errorf("database down, cached query: %d, want 200", code)
	}
	if code, _ := get(t, h, "/api/v1/queries/8"); code != 503 {
		t.Errorf("database down, unknown query: %d, want 503", code)
	}
}

func TestList(t *testing.T) {
	h := New(NewQueries(&fakeLookup{}, fakeTracker{
		{Datname: "app", Username: "alice", QueryID: 1, Calls: 10, ExecTimeSeconds: 2.5, PlanChanges: 1},
		{Datname: "app", Username: "bob", QueryID: 2, Calls: 1, ExecTimeSeconds: 0.1},
	}, time.Second, quiet))

	code, body := get(t, h, "/api/v1/queries?limit=1")
	want := `[{"queryid":"1","datname":"app","username":"alice","calls":10,"exec_time_seconds":2.5,"plan_changes":1}]`
	if code != 200 || body != want {
		t.Errorf("GET list = %d %s, want 200 %s", code, body, want)
	}
	if code, _ := get(t, h, "/api/v1/queries?limit=0"); code != 400 {
		t.Errorf("limit=0: %d, want 400", code)
	}
	// An empty list is [], not null.
	if _, body := get(t, New(NewQueries(&fakeLookup{}, fakeTracker{}, time.Second, quiet)), "/api/v1/queries"); body != "[]" {
		t.Errorf("empty list = %s, want []", body)
	}
}

func TestCacheEvictsOldest(t *testing.T) {
	c := newCache(2)
	for id := int64(1); id <= 3; id++ {
		c.put(collector.QueryInfo{QueryID: id})
	}
	if _, ok := c.get(1); ok {
		t.Error("query 1 still cached, want evicted")
	}
	if _, ok := c.get(3); !ok {
		t.Error("query 3 not cached")
	}
}

func TestReport(t *testing.T) {
	h := New(NewQueries(&fakeLookup{}, fakeTracker{}, time.Second, quiet))

	code, body := get(t, h, "/api/v1/report")
	if code != 200 || !strings.Contains(body, `"advisor":"settings.plan_capture"`) || !strings.Contains(body, `"errors_by_sqlcode":{"57014":2}`) {
		t.Errorf("GET report = %d %s", code, body)
	}
	if code, body := get(t, h, "/api/v1/report?format=xml"); code != 400 {
		t.Errorf("GET report?format=xml = %d %s, want 400", code, body)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/report?format=markdown", nil))
	if ct := rec.Header().Get("Content-Type"); rec.Code != 200 || ct != "text/markdown; charset=utf-8" ||
		!strings.HasPrefix(rec.Body.String(), "# pg_stat_monitor snapshot report") {
		t.Errorf("markdown report = %d %q %.80q", rec.Code, ct, rec.Body.String())
	}
}
