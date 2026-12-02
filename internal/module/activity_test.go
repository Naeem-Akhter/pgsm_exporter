package module

import (
	"context"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeActivity struct {
	queryIDs string
	sessions []SessionStat
	blocking []BlockStat
}

func (f fakeActivity) QueryIDs(context.Context) (string, error)        { return f.queryIDs, nil }
func (f fakeActivity) Sessions(context.Context) ([]SessionStat, error) { return f.sessions, nil }
func (f fakeActivity) Blocking(context.Context) ([]BlockStat, error)   { return f.blocking, nil }

// collectModule adapts a Module to prometheus.Collector for testutil.
type collectModule struct{ m Module }

func (c collectModule) Describe(ch chan<- *prometheus.Desc) { c.m.Describe(ch) }
func (c collectModule) Collect(ch chan<- prometheus.Metric) {
	_ = c.m.Collect(context.Background(), ch)
}

func TestActivity(t *testing.T) {
	src := fakeActivity{
		queryIDs: "auto",
		sessions: []SessionStat{
			{Datname: "app", State: "active", QueryID: 11, Sessions: 3},
			{Datname: "app", State: "active", WaitEventType: "Lock", QueryID: 12, Sessions: 2},
			{Datname: "app", State: "idle in transaction", WaitEventType: "Client", QueryID: 13, Sessions: 1},
			{Datname: "app", State: "idle", WaitEventType: "Client", QueryID: 14, Sessions: 5}, // idle: not per query
			{Datname: "app", State: "active", WaitEventType: "Lock", Sessions: 1},              // no query id yet
		},
		blocking: []BlockStat{
			{Datname: "app", BlockingQueryID: 13, BlockingState: "idle in transaction", Blocked: 3, MaxWaitSeconds: 42.5},
			{Datname: "app", BlockingQueryID: 11, BlockingState: "active", Blocked: 1, MaxWaitSeconds: 0.5},
		},
	}
	a := NewActivity(src, 2)

	want := `
# HELP pg_locks_blocked_max_wait_seconds Longest current lock wait among the sessions blocked by the given query.
# TYPE pg_locks_blocked_max_wait_seconds gauge
pg_locks_blocked_max_wait_seconds{blocking_queryid="11",blocking_state="active",datname="app"} 0.5
pg_locks_blocked_max_wait_seconds{blocking_queryid="13",blocking_state="idle in transaction",datname="app"} 42.5
# HELP pg_locks_blocked_sessions Sessions waiting for a lock held by a session running (or, idle in a transaction, last running) the given query; the top --collector.activity.top-n.
# TYPE pg_locks_blocked_sessions gauge
pg_locks_blocked_sessions{blocking_queryid="11",blocking_state="active",datname="app"} 1
pg_locks_blocked_sessions{blocking_queryid="13",blocking_state="idle in transaction",datname="app"} 3
# HELP pg_stat_activity_query_sessions Non-idle client sessions per query (pg_stat_monitor's queryid), state and wait event type; the top --collector.activity.top-n.
# TYPE pg_stat_activity_query_sessions gauge
pg_stat_activity_query_sessions{datname="app",queryid="11",state="active",wait_event_type=""} 3
pg_stat_activity_query_sessions{datname="app",queryid="12",state="active",wait_event_type="Lock"} 2
# HELP pg_stat_activity_sessions Client sessions by database, state and wait event type (empty when not waiting).
# TYPE pg_stat_activity_sessions gauge
pg_stat_activity_sessions{datname="app",state="active",wait_event_type=""} 3
pg_stat_activity_sessions{datname="app",state="active",wait_event_type="Lock"} 3
pg_stat_activity_sessions{datname="app",state="idle",wait_event_type="Client"} 5
pg_stat_activity_sessions{datname="app",state="idle in transaction",wait_event_type="Client"} 1
`
	if err := testutil.CollectAndCompare(collectModule{a}, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

func TestActivityDetect(t *testing.T) {
	for _, tt := range []struct {
		setting string
		ok      bool
	}{{"auto", true}, {"on", true}, {"regress", true}, {"off", false}} {
		ok, reason, err := NewActivity(fakeActivity{queryIDs: tt.setting}, 1).Detect(context.Background())
		if err != nil || ok != tt.ok || (!ok && reason == "") {
			t.Errorf("compute_query_id=%s: ok %v, reason %q, err %v; want ok %v", tt.setting, ok, reason, err, tt.ok)
		}
	}
}
