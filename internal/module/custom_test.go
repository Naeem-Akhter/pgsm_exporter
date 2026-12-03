package module

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func writeConfig(t *testing.T, yml string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "q.yml")
	if err := os.WriteFile(p, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadCustomConfigExample(t *testing.T) {
	cfg, err := LoadCustomConfig("../../docs/custom-queries.example.yml")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Queries) != 4 || cfg.Queries[1].MaxSeries != 50 || cfg.Queries[0].MaxSeries != 100 {
		t.Errorf("unexpected config: %+v", cfg.Queries)
	}
}

func TestLoadCustomConfigErrors(t *testing.T) {
	const ok = "queries:\n  - name: q\n    sql: SELECT 1 AS v\n    metrics: [{column: v, name: my_v}]\n"
	for name, yml := range map[string]string{
		"unknown key":      strings.Replace(ok, "sql:", "sequel:", 1),
		"no queries":       "queries: []\n",
		"no metrics":       "queries:\n  - name: q\n    sql: SELECT 1\n",
		"bad metric name":  strings.Replace(ok, "my_v", "my-v", 1),
		"reserved prefix":  strings.Replace(ok, "my_v", "pg_stat_monitor_v", 1),
		"bad type":         strings.Replace(ok, "name: my_v}", "name: my_v, type: histogram}", 1),
		"duplicate metric": ok + "  - name: q2\n    sql: SELECT 1 AS v\n    metrics: [{column: v, name: my_v}]\n",
		"bad label":        strings.Replace(ok, "    metrics:", "    labels: [__x]\n    metrics:", 1),
	} {
		if _, err := LoadCustomConfig(writeConfig(t, yml)); err == nil {
			t.Errorf("%s: loaded, want an error", name)
		}
	}
	if _, err := LoadCustomConfig(writeConfig(t, ok)); err != nil {
		t.Errorf("valid config: %v", err)
	}
}

type fakeCustom struct {
	version int
	exts    map[string]bool
	rows    map[string][]CustomRow
	fail    map[string]bool
	ran     []string
}

func (f *fakeCustom) ServerVersion(context.Context) (int, error)          { return f.version, nil }
func (f *fakeCustom) Extensions(context.Context) (map[string]bool, error) { return f.exts, nil }
func (f *fakeCustom) Run(_ context.Context, q CustomQuery) ([]CustomRow, error) {
	f.ran = append(f.ran, q.Name)
	if f.fail[q.Name] {
		return nil, errors.New("boom")
	}
	return f.rows[q.Name], nil
}

func TestCustomCollect(t *testing.T) {
	cfg := &CustomConfig{Queries: []CustomQuery{
		{Name: "sizes", SQL: "x", Labels: []string{"db"}, MaxSeries: 2,
			Metrics: []CustomMetric{{Column: "b", Name: "my_db_bytes", Type: "gauge", Help: "Size."}}},
		{Name: "needs_ext", SQL: "x", RequiresExtension: "pg_x",
			Metrics: []CustomMetric{{Column: "v", Name: "my_x", Type: "gauge", Help: "X."}}},
		{Name: "needs_19", SQL: "x", MinServerVersion: 190000,
			Metrics: []CustomMetric{{Column: "v", Name: "my_19", Type: "gauge", Help: "19."}}},
		{Name: "broken", SQL: "x",
			Metrics: []CustomMetric{{Column: "v", Name: "my_broken", Type: "counter", Help: "B."}}},
	}}
	src := &fakeCustom{
		version: 180001,
		exts:    map[string]bool{},
		rows: map[string][]CustomRow{"sizes": {
			{Labels: []string{"a"}, Values: []float64{10}},
			{Labels: []string{"a"}, Values: []float64{11}}, // duplicate labels
			{Labels: []string{"b"}, Values: []float64{20}},
			{Labels: []string{"c"}, Values: []float64{30}}, // over max_series
		}},
		fail: map[string]bool{"broken": true},
	}
	c := NewCustom(cfg, src)

	want := `
# HELP my_db_bytes Size.
# TYPE my_db_bytes gauge
my_db_bytes{db="a"} 10
my_db_bytes{db="b"} 20
# HELP pgsm_exporter_custom_query_up Whether the custom query ran in the last scrape (1), failed (0); absent when skipped for its requirements.
# TYPE pgsm_exporter_custom_query_up gauge
pgsm_exporter_custom_query_up{query="broken"} 0
pgsm_exporter_custom_query_up{query="sizes"} 1
# HELP pgsm_exporter_custom_query_errors_total Failed runs of each custom query.
# TYPE pgsm_exporter_custom_query_errors_total counter
pgsm_exporter_custom_query_errors_total{query="broken"} 1
pgsm_exporter_custom_query_errors_total{query="needs_19"} 0
pgsm_exporter_custom_query_errors_total{query="needs_ext"} 0
pgsm_exporter_custom_query_errors_total{query="sizes"} 0
# HELP pgsm_exporter_custom_series_dropped_total Rows dropped because a custom query returned more than its max_series, or a duplicate label set.
# TYPE pgsm_exporter_custom_series_dropped_total counter
pgsm_exporter_custom_series_dropped_total{query="broken"} 0
pgsm_exporter_custom_series_dropped_total{query="needs_19"} 0
pgsm_exporter_custom_series_dropped_total{query="needs_ext"} 0
pgsm_exporter_custom_series_dropped_total{query="sizes"} 2
`
	if err := testutil.CollectAndCompare(collectModule{c}, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
	if strings.Join(src.ran, ",") != "sizes,broken" {
		t.Errorf("ran %v, want sizes and broken only", src.ran)
	}
}

func TestToFloat(t *testing.T) {
	var num pgtype.Numeric
	if err := num.Scan("12.5"); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		in   any
		want float64
		ok   bool
	}{
		{int64(3), 3, true}, {int32(4), 4, true}, {2.5, 2.5, true}, {true, 1, true},
		{num, 12.5, true}, {nil, 0, false}, {pgtype.Numeric{}, 0, false},
	} {
		got, ok, err := toFloat(tt.in)
		if err != nil || got != tt.want || ok != tt.ok {
			t.Errorf("toFloat(%#v) = %v, %v, %v; want %v, %v", tt.in, got, ok, err, tt.want, tt.ok)
		}
	}
	if _, _, err := toFloat("text"); err == nil {
		t.Error("toFloat(text) succeeded, want an error")
	}
}
