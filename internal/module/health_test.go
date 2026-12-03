package module

import (
	"context"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeHealth struct{ s HealthSnapshot }

func (f fakeHealth) Snapshot(context.Context, int) (HealthSnapshot, error) { return f.s, nil }

func TestHealth(t *testing.T) {
	src := fakeHealth{HealthSnapshot{
		Server: HealthServer{MaxConnections: 100, Connections: 7, AutovacuumWorkers: 1, StartTime: 1.7e9},
		Databases: []HealthDatabase{{Datname: "app", XactCommit: 10, BlksHit: 90, BlksRead: 10,
			SizeBytes: 1 << 20, FrozenXIDAge: 1000}},
		Checkpoints:        HealthCheckpoints{Timed: 3, Requested: 1, WriteMillis: 1500, SyncMillis: 20, BuffersWritten: 99},
		Replicas:           []HealthReplica{{ApplicationName: "standby1", State: "streaming", ReplayLagSeconds: 0.5, ReplayLagBytes: 4096}},
		ReplayDelaySeconds: -1, // a primary
		DeadTupleTables:    []HealthTable{{Schema: "public", Table: "orders", DeadTuples: 5000}},
	}}
	want := `
# HELP pg_checkpoint_write_seconds_total Time spent writing checkpoint buffers.
# TYPE pg_checkpoint_write_seconds_total counter
pg_checkpoint_write_seconds_total 1.5
# HELP pg_connections Client connections, of all states.
# TYPE pg_connections gauge
pg_connections 7
# HELP pg_in_recovery 1 if the server is a standby replaying WAL.
# TYPE pg_in_recovery gauge
pg_in_recovery 0
# HELP pg_replication_replay_lag_bytes On a primary: how far each standby's replay is behind, in WAL bytes.
# TYPE pg_replication_replay_lag_bytes gauge
pg_replication_replay_lag_bytes{application_name="standby1",state="streaming"} 4096
# HELP pg_stat_database_blks_hit_total Blocks found in shared buffers.
# TYPE pg_stat_database_blks_hit_total counter
pg_stat_database_blks_hit_total{datname="app"} 90
# HELP pg_table_dead_tuples Dead tuples, for the tables with the most in the connected database (--collector.health.tables-top-n).
# TYPE pg_table_dead_tuples gauge
pg_table_dead_tuples{relname="orders",schemaname="public"} 5000
`
	c := collectModule{NewHealth(src, 10)}
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), metricNamesOf(want)...); err != nil {
		t.Error(err)
	}
	// A primary has no replay delay series.
	if n := testutil.CollectAndCount(c, "pg_replication_replay_delay_seconds"); n != 0 {
		t.Errorf("replay delay on a primary: %d series, want 0", n)
	}
	if n := testutil.CollectAndCount(c); n != 22 {
		t.Errorf("%d series in total, want 22", n)
	}
}

func TestCustomRejectsHealthNames(t *testing.T) {
	yml := "queries:\n  - name: q\n    sql: SELECT 1 AS v\n    metrics: [{column: v, name: pg_database_size_bytes}]\n"
	if _, err := LoadCustomConfig(writeConfig(t, yml)); err == nil {
		t.Error("custom query reusing pg_database_size_bytes loaded, want an error")
	}
}

// metricNamesOf returns the names from "# TYPE <name> ..." lines.
func metricNamesOf(text string) []string {
	var names []string
	for _, line := range strings.Split(text, "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[1] == "TYPE" {
			names = append(names, f[2])
		}
	}
	return names
}
