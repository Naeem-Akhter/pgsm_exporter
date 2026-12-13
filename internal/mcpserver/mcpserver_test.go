package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/api"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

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

var tracked = fakeTracker{
	{Datname: "app", Username: "alice", QueryID: 1, Calls: 4, ExecTimeSeconds: 2},
	{Datname: "app", Username: "bob", QueryID: 2, Calls: 10, ExecTimeSeconds: 1, PlanChanges: 1},
	{Datname: "app", Username: "bob", QueryID: -9007199254740993, Calls: 0, ExecTimeSeconds: 0.5, PlanChanges: 3},
}

func session(t *testing.T, lookup api.Lookup) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	srv := New([]Target{{Queries: api.NewQueries(lookup, tracked, time.Second, quiet)}}, "test")
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// call returns the tool's structured output as compact JSON, or its error
// text prefixed with "error: ".
func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if res.IsError {
		return "error: " + res.Content[0].(*mcp.TextContent).Text
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTools(t *testing.T) {
	seen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cs := session(t, &fakeLookup{infos: map[int64]collector.QueryInfo{
		-9007199254740993: {QueryID: -9007199254740993, Query: "SELECT * FROM orders WHERE id = $1", Command: "SELECT",
			Relations: []string{"public.orders"}, Plan: "Index Scan using orders_pkey on orders",
			Databases: []string{"app"}, Users: []string{"bob"}, LastSeen: seen},
	}})

	tests := []struct {
		name, tool string
		args       map[string]any
		want       string
	}{
		{"top default", "top_queries", nil,
			`{"queries":[` +
				`{"queryid":"1","datname":"app","username":"alice","calls":4,"exec_time_seconds":2,"mean_time_ms":500,"plan_changes":0},` +
				`{"queryid":"2","datname":"app","username":"bob","calls":10,"exec_time_seconds":1,"mean_time_ms":100,"plan_changes":1},` +
				`{"queryid":"-9007199254740993","datname":"app","username":"bob","calls":0,"exec_time_seconds":0.5,"mean_time_ms":0,"plan_changes":3}]}`},
		{"top limit", "top_queries", map[string]any{"limit": 1},
			`{"queries":[{"queryid":"1","datname":"app","username":"alice","calls":4,"exec_time_seconds":2,"mean_time_ms":500,"plan_changes":0}]}`},
		{"top limit too big", "top_queries", map[string]any{"limit": 101}, "error: limit must be between 1 and 100"},
		{"plan changes, most first", "plan_changes", nil,
			`{"queries":[` +
				`{"queryid":"-9007199254740993","datname":"app","username":"bob","calls":0,"exec_time_seconds":0.5,"mean_time_ms":0,"plan_changes":3},` +
				`{"queryid":"2","datname":"app","username":"bob","calls":10,"exec_time_seconds":1,"mean_time_ms":100,"plan_changes":1}]}`},
		{"plan changes limit", "plan_changes", map[string]any{"limit": 1},
			`{"queries":[{"queryid":"-9007199254740993","datname":"app","username":"bob","calls":0,"exec_time_seconds":0.5,"mean_time_ms":0,"plan_changes":3}]}`},
		{"get query", "get_query", map[string]any{"queryid": "-9007199254740993"},
			`{"queryid":"-9007199254740993","query":"SELECT * FROM orders WHERE id = $1","command":"SELECT",` +
				`"relations":["public.orders"],"plan":"Index Scan using orders_pkey on orders","databases":["app"],` +
				`"users":["bob"],"applications":[],"last_seen":"2026-12-01T10:00:00Z","cached":false}`},
		{"get query not found", "get_query", map[string]any{"queryid": "7"}, "error: " + api.ErrNotFound.Error()},
		{"get query bad id", "get_query", map[string]any{"queryid": "abc"}, `error: queryid must be a 64-bit integer, got "abc"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := call(t, cs, tt.tool, tt.args); got != canonical(t, tt.want) {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

// canonical re-encodes JSON with sorted keys, as call returns it; error
// strings pass through.
func canonical(t *testing.T, s string) string {
	t.Helper()
	if strings.HasPrefix(s, "error: ") {
		return s
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func TestGetQueryUnavailable(t *testing.T) {
	cs := session(t, &fakeLookup{err: errors.New("connection refused")})
	want := "error: " + api.ErrUnavailable.Error()
	if got := call(t, cs, "get_query", map[string]any{"queryid": "1"}); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestToolsAreReadOnly(t *testing.T) {
	cs := session(t, &fakeLookup{})
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		if a := tool.Annotations; a == nil || !a.ReadOnlyHint {
			t.Errorf("%s: not annotated read-only", tool.Name)
		}
		if tool.OutputSchema == nil {
			t.Errorf("%s: no output schema", tool.Name)
		}
	}
	if got := strings.Join(names, ","); got != "compare_windows,get_query,plan_changes,snapshot_report,top_queries" {
		t.Errorf("tools = %s", got)
	}
}

// TestHTTP checks the transport as a client sees it: plain JSON over POST,
// no session header, and cross-site and DNS-rebinding requests refused.
func TestHTTP(t *testing.T) {
	srv := httptest.NewServer(Handler(New([]Target{{Queries: api.NewQueries(&fakeLookup{}, tracked, time.Second, quiet)}}, "test")))
	defer srv.Close()

	post := func(body string, header map[string]string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range header {
			if k == "Host" {
				req.Host = v
				continue
			}
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"curl","version":"1"}}}`
	resp := post(init, nil)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize: %d %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type %q, want application/json", ct)
	}
	if id := resp.Header.Get("Mcp-Session-Id"); id != "" {
		t.Errorf("stateless server set Mcp-Session-Id %q", id)
	}
	if !strings.Contains(string(body), `"name":"pgsm_exporter"`) || !strings.Contains(string(body), "pg_stat_monitor") {
		t.Errorf("initialize result lacks server name or instructions: %s", body)
	}

	resp = post(init, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site request: %d, want 403", resp.StatusCode)
	}

	// DNS rebinding: a loopback connection naming another host.
	resp = post(init, map[string]string{"Host": "evil.example"})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("non-loopback Host on loopback: %d, want 403", resp.StatusCode)
	}
}

func TestSnapshotReport(t *testing.T) {
	cs := session(t, &fakeLookup{})
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "snapshot_report"})
	if err != nil || res.IsError {
		t.Fatalf("snapshot_report: %v %+v", err, res)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.HasPrefix(text, "# pg_stat_monitor snapshot report") {
		t.Errorf("text content is not the Markdown report: %.80q", text)
	}
	b, _ := json.Marshal(res.StructuredContent)
	if !strings.Contains(string(b), `"pg_stat_monitor_version":"2.4.1"`) {
		t.Errorf("structured content: %s", b)
	}
}
