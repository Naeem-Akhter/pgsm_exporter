//go:build integration

package module

import (
	"context"
	"testing"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/testpg"
)

// TestStatementsIntegration runs a query between two reads, as the
// least-privilege role, and checks the module counts exactly those calls
// under the same queryid pg_stat_monitor gives the query.
func TestStatementsIntegration(t *testing.T) {
	ctx := context.Background()
	addr := testpg.Start(t, "shared_preload_libraries=pg_stat_monitor,pg_stat_statements")
	super := testpg.Pool(t, addr, "postgres", "postgres")
	if _, err := super.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS pg_stat_statements`); err != nil {
		t.Fatal(err)
	}
	s := NewStatements(PGStatements{testpg.Pool(t, addr, "pgsm_exporter", "postgres")}, 100)
	if ok, reason, err := s.Detect(ctx); err != nil || !ok {
		t.Fatalf("Detect = %v, %q, %v; want available", ok, reason, err)
	}
	read := func() {
		t.Helper()
		info, err := s.src.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		stats, err := s.src.Statements(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s.add(stats, info.StatsReset)
	}

	const q = `SELECT $1::int AS pgss_it`
	if _, err := super.Exec(ctx, q, 0); err != nil { // history before the first read
		t.Fatal(err)
	}
	read()
	const n = 7
	for i := range n {
		if _, err := super.Exec(ctx, q, i); err != nil {
			t.Fatal(err)
		}
	}
	read()

	var id int64
	if err := super.QueryRow(ctx, `SELECT queryid FROM pg_stat_monitor WHERE query = $1 LIMIT 1`, q).Scan(&id); err != nil {
		t.Fatalf("find query in pg_stat_monitor: %v", err)
	}
	got := s.totals[stmtKey{"postgres", "postgres", id}]
	if got == nil || got.Calls != n {
		t.Fatalf("calls for pg_stat_monitor's queryid %d = %+v, want %d (pg_stat_statements and pg_stat_monitor must agree on queryid)", id, got, n)
	}

	// A full reset must not make the counters go down.
	if _, err := super.Exec(ctx, `SELECT pg_stat_statements_reset()`); err != nil {
		t.Fatal(err)
	}
	if _, err := super.Exec(ctx, q, 1); err != nil {
		t.Fatal(err)
	}
	read()
	if c := s.totals[stmtKey{"postgres", "postgres", id}].Calls; c != n+1 {
		t.Errorf("calls after reset = %d, want %d", c, n+1)
	}
}
