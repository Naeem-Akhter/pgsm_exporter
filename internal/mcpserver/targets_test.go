package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/api"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

func connect(t *testing.T, targets []Target) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := New(targets, "test").Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func named(name string, tr api.Tracker) Target {
	q := api.NewQueries(&fakeLookup{}, tr, time.Second, quiet)
	q.SetTarget(name)
	return Target{Name: name, Queries: q}
}

// TestTargets checks that each tool answers for the target it is asked
// about, and only for a known one.
func TestTargets(t *testing.T) {
	cs := connect(t, []Target{
		named("orders", fakeTracker{{Datname: "app", Username: "alice", QueryID: 1, Calls: 2, ExecTimeSeconds: 1}}),
		named("billing", &comparer{fakeTracker: fakeTracker{{Datname: "bill", Username: "bob", QueryID: 2, PlanChanges: 1}}}),
	})

	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		want, not  string
	}{
		{"list", "list_targets", nil, `"target":"orders"`, ""},
		{"orders", "top_queries", map[string]any{"target": "orders"}, `"datname":"app"`, `"bill"`},
		{"billing", "top_queries", map[string]any{"target": "billing"}, `"datname":"bill"`, `"app"`},
		{"plan changes", "plan_changes", map[string]any{"target": "orders"}, `{"queries":[]}`, ""},
		{"report", "snapshot_report", map[string]any{"target": "billing"}, `"target":"billing"`, ""},
		{"compare", "compare_windows", map[string]any{"target": "billing"}, `"target":"billing"`, ""},
		{"no history", "compare_windows", map[string]any{"target": "orders"}, "error: " + collector.ErrCompareDisabled.Error(), ""},
		{"get query", "get_query", map[string]any{"target": "orders", "queryid": "7"}, "error: " + api.ErrNotFound.Error(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := call(t, cs, tc.tool, tc.args)
			if !strings.Contains(got, tc.want) || (tc.not != "" && strings.Contains(got, tc.not)) {
				t.Errorf("got %s, want %q and not %q", got, tc.want, tc.not)
			}
		})
	}

	// The Markdown names the server too: it is what gets pasted around.
	for tool, want := range map[string]string{
		"snapshot_report": "# pg_stat_monitor snapshot report: billing\n",
		"compare_windows": "## Queries on billing in ",
	} {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"target": "billing"}})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", tool, err, res)
		}
		if text := res.Content[0].(*mcp.TextContent).Text; !strings.HasPrefix(text, want) {
			t.Errorf("%s: %.80q, want prefix %q", tool, text, want)
		}
	}

	// A missing or unknown target is refused, naming the choices.
	for _, args := range []map[string]any{nil, {"target": "nope"}} {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "top_queries", Arguments: args})
		if err == nil && !res.IsError {
			t.Errorf("top_queries %v: no error", args)
		}
	}
}

// TestTargetInSchema: with several servers every tool requires a target
// from the list; with one, no tool mentions it.
func TestTargetInSchema(t *testing.T) {
	schemas := func(cs *mcp.ClientSession) map[string]string {
		res, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, tool := range res.Tools {
			b, _ := json.Marshal(tool.InputSchema)
			m[tool.Name] = string(b)
		}
		return m
	}
	multi := schemas(connect(t, []Target{named("orders", tracked), named("billing", tracked)}))
	if _, ok := multi["list_targets"]; !ok || len(multi) != 6 {
		t.Errorf("tools with targets: %v", multi)
	}
	for name, s := range multi {
		if name == "list_targets" {
			continue
		}
		if !strings.Contains(s, `"enum":["orders","billing"]`) || !strings.Contains(s, `"required":[`) {
			t.Errorf("%s does not require a known target: %s", name, s)
		}
	}
	for name, s := range schemas(session(t, &fakeLookup{})) {
		if strings.Contains(s, `"target"`) {
			t.Errorf("%s mentions a target with a single server: %s", name, s)
		}
	}
}
