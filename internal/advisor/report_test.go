package advisor

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

func TestBuild(t *testing.T) {
	s := snap(
		collector.QuerySnapshot{
			QueryStat: collector.QueryStat{Datname: "app", Username: "web", QueryID: -9007199254740993,
				Calls: 100, ExecTimeMillis: 3000, Rows: 250, SharedBlksHit: 900, SharedBlksRead: 100,
				Resp: []int64{0, 99, 1, 0}},
			Errors: map[string]int64{"40P01": 1},
		},
		q(2, 10, 100),
	)
	s.LastBucket = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	s.ErrorsBySQLCode = map[string]int64{"40P01": 1, "57014": 3}
	r := Build(context.Background(), s, nil, time.Date(2026, 12, 3, 10, 1, 30, 0, time.UTC))

	got, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"generated_at":"2026-12-03T10:01:30Z","pg_stat_monitor_version":"2.4.1",` +
		`"settings":{"bucket_seconds":60,"max_buckets":10,"plan_capture":true,"comments_capture":false,"normalized_query":true},` +
		`"summary":{"tracked_queries":2,"total_calls":110,"total_exec_time_seconds":4,"last_bucket":"2026-12-03T10:00:00Z","missed_buckets":0},` +
		`"findings":[],"top_queries":[` +
		`{"queryid":"-9007199254740993","datname":"app","username":"web","calls":100,"exec_time_seconds":3,"share":0.75,"mean_ms":30,"p99_ms":100,"cache_hit_ratio":0.9,"rows_per_call":2.5,"plan_changes":0,"errors":1},` +
		`{"queryid":"2","datname":"app","username":"web","calls":10,"exec_time_seconds":1,"share":0.25,"mean_ms":100,"rows_per_call":0,"plan_changes":0,"errors":0}],` +
		`"errors_by_sqlcode":{"40P01":1,"57014":3}}`
	if string(got) != want {
		t.Errorf("report JSON\n got %s\nwant %s", got, want)
	}

	wantMD := "# pg_stat_monitor snapshot report\n\n" +
		"Generated 2026-12-03T10:01:30Z by pgsm_exporter. pg_stat_monitor 2.4.1; buckets of 60s × 10; plan capture on, comment capture off, normalized query text on.\n\n" +
		"Totals since the exporter started tracking each query: 2 queries, 110 calls, 4.0 s of execution time, up to the bucket starting 2026-12-03T10:00:00Z.\n\n" +
		"## Findings\n\nNone.\n\n" +
		"## Top queries\n\n" +
		"| queryid | database | user | calls | time | share | mean | p99 ≤ | cache hit | rows/call | plan changes | errors |\n" +
		"|---|---|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|\n" +
		"| `-9007199254740993` | app | web | 100 | 3.0 s | 75.0% | 30 ms | 100 ms | 90.0% | 2.5 | 0 | 1 |\n" +
		"| `2` | app | web | 10 | 1.0 s | 25.0% | 100 ms |  |  | 0.0 | 0 | 0 |\n" +
		"\nThe SQL behind a queryid: `/api/v1/queries/<queryid>`.\n\n" +
		"## Errors by SQLSTATE\n\n| SQLSTATE | failed executions |\n|---|--:|\n| 57014 | 3 |\n| 40P01 | 1 |\n\n"
	if md := r.Markdown(); md != wantMD {
		t.Errorf("Markdown\n got:\n%s\nwant:\n%s", md, wantMD)
	}
}

func TestBuildEmpty(t *testing.T) {
	r := Build(context.Background(), collector.Snapshot{}, nil, time.Unix(0, 0))
	got, _ := json.Marshal(r)
	// Empty lists and maps, not null, so clients need no null checks.
	want := `{"generated_at":"1970-01-01T00:00:00Z","pg_stat_monitor_version":"",` +
		`"settings":{"bucket_seconds":0,"max_buckets":0,"plan_capture":false,"comments_capture":false,"normalized_query":false},` +
		`"summary":{"tracked_queries":0,"total_calls":0,"total_exec_time_seconds":0,"last_bucket":"0001-01-01T00:00:00Z","missed_buckets":0},` +
		`"findings":[{"advisor":"exporter.no_data","severity":"info","title":"No pg_stat_monitor data yet",` +
		`"detail":"The exporter has not scraped pg_stat_monitor successfully yet, or the extension is not installed in the connected database.",` +
		`"advice":"Check pg_up and pg_stat_monitor_installed, and that Prometheus scrapes the exporter."}],` +
		`"top_queries":[],"errors_by_sqlcode":{}}`
	if string(got) != want {
		t.Errorf("empty report\n got %s\nwant %s", got, want)
	}
}
