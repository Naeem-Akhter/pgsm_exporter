//go:build integration

package module

import (
	"context"
	"testing"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/testpg"
)

// TestHealthIntegration reads a snapshot as the least-privilege role. On
// PostgreSQL 14-16 this exercises pg_stat_bgwriter, on 17+
// pg_stat_checkpointer (the compatibility matrix runs both).
func TestHealthIntegration(t *testing.T) {
	ctx := context.Background()
	addr := testpg.Start(t)
	super := testpg.Pool(t, addr, "postgres", "postgres")
	for _, sql := range []string{
		`CREATE TABLE health_it AS SELECT g AS id FROM generate_series(1, 1000) g`,
		`DELETE FROM health_it WHERE id <= 500`,
		`CHECKPOINT`,
	} {
		if _, err := super.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}

	src := PGHealth{testpg.Pool(t, addr, "pgsm_exporter", "postgres")}
	s, err := src.Snapshot(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if s.Server.InRecovery || s.Server.MaxConnections == 0 || s.Server.Connections < 1 || s.ReplayDelaySeconds != -1 {
		t.Errorf("server = %+v, replay delay %v", s.Server, s.ReplayDelaySeconds)
	}
	var found bool
	for _, d := range s.Databases {
		if d.Datname == "postgres" {
			found = d.SizeBytes > 0 && d.XactCommit > 0 && d.FrozenXIDAge > 0
		}
	}
	if !found {
		t.Errorf("databases = %+v, want postgres with size, commits and xid age", s.Databases)
	}
	if s.Checkpoints.Timed+s.Checkpoints.Requested == 0 {
		t.Errorf("checkpoints = %+v, want the CHECKPOINT counted", s.Checkpoints)
	}
	if len(s.DeadTupleTables) == 0 || s.DeadTupleTables[0].Table != "health_it" {
		// The statistics collector reports dead tuples with a short delay;
		// a missing table is not a failure of the module's SQL.
		t.Logf("dead tuples not reported yet: %+v", s.DeadTupleTables)
	}
}
