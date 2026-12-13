package mcpserver

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/api"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// comparer is a tracker that can compare, recording the windows asked for.
type comparer struct {
	fakeTracker
	window, offset time.Duration
}

func (c *comparer) CompareWindows(window, offset time.Duration) (collector.Comparison, error) {
	c.window, c.offset = window, offset
	at := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)
	return collector.Comparison{
		AfterFrom: at, AfterTo: at.Add(window), BeforeFrom: at.Add(-offset), BeforeTo: at.Add(window - offset),
		Bounds: []float64{0.001, 0.1, math.Inf(1)}, PlanCapture: true,
		Rows: []collector.ComparisonRow{{QueryID: 42, Datname: "app",
			Before:     collector.WindowStat{Calls: 100, ExecTimeMillis: 50, Resp: []int64{100, 0, 0}},
			After:      collector.WindowStat{Calls: 100, ExecTimeMillis: 5000, Resp: []int64{0, 100, 0}},
			PlanBefore: "Index Scan using t_pkey on t", PlanAfter: "Seq Scan on t", PlanChangedAt: at.Add(time.Minute)}},
	}, nil
}

func (c *comparer) CompareValues(string, string) (collector.Comparison, error) {
	return collector.Comparison{}, collector.ErrCompareByUnset
}

func (c *comparer) CompareValuesHeld() ([]collector.ComparedValue, error) {
	return nil, collector.ErrCompareByUnset
}

func TestCompareWindowsTool(t *testing.T) {
	tr := &comparer{}
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := New([]Target{{Queries: api.NewQueries(&fakeLookup{}, tr, time.Second, quiet)}}, "test").Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "compare_windows", Arguments: map[string]any{"window": "30m", "offset": "1h"}})
	if err != nil || res.IsError {
		t.Fatalf("err %v, result %+v", err, res)
	}
	if tr.window != 30*time.Minute || tr.offset != time.Hour {
		t.Errorf("asked window %v offset %v", tr.window, tr.offset)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	for _, want := range []string{"1 regressed", "| regressed | 42 | app |", `from "Index Scan using t_pkey on t" to "Seq Scan on t"`} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	if got := call(t, cs, "compare_windows", map[string]any{"before": "v1", "after": "v2"}); got != "error: "+collector.ErrCompareByUnset.Error() {
		t.Errorf("release comparison without --pgsm.compare-by: %s", got)
	}
	if got := call(t, cs, "compare_windows", map[string]any{"datname": "billing"}); !strings.Contains(got, `"queries":[]`) {
		t.Errorf("filtered to another database: %s", got)
	}
	if got := call(t, cs, "compare_windows", map[string]any{"window": "7m"}); !strings.Contains(got, "multiple of 5m0s") {
		t.Errorf("bad window: %s", got)
	}

	// The default tracker cannot compare.
	if got := call(t, session(t, &fakeLookup{}), "compare_windows", nil); got != "error: "+collector.ErrCompareDisabled.Error() {
		t.Errorf("no comparer: %s", got)
	}
}
