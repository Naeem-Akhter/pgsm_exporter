//go:build integration

package module

import (
	"context"
	"testing"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/testpg"
)

// TestWaitSamplingIntegration runs a sleeping query between two reads and
// checks its wait time is attributed to pg_stat_monitor's queryid for it,
// read as the least-privilege role.
func TestWaitSamplingIntegration(t *testing.T) {
	ctx := context.Background()
	addr := testpg.Start(t, "shared_preload_libraries=pg_stat_monitor,pg_wait_sampling")
	super := testpg.Pool(t, addr, "postgres", "postgres")
	w := NewWaitSampling(PGWaitSampling{testpg.Pool(t, addr, "pgsm_exporter", "postgres")}, 10)

	if ok, reason, err := w.Detect(ctx); err != nil || !ok {
		t.Fatalf("Detect = %v, %q, %v; want available", ok, reason, err)
	}
	read := func() {
		t.Helper()
		rows, err := w.src.Profile(ctx)
		if err != nil {
			t.Fatal(err)
		}
		w.add(rows)
	}

	read() // primes
	const sleepSQL = `SELECT pg_sleep(0.5) AS it_wait`
	if _, err := super.Exec(ctx, sleepSQL); err != nil {
		t.Fatal(err)
	}
	read()

	var id int64
	if err := super.QueryRow(ctx, `SELECT queryid FROM pg_stat_monitor WHERE query = $1 LIMIT 1`, sleepSQL).Scan(&id); err != nil {
		t.Fatalf("find query in pg_stat_monitor: %v", err)
	}
	got := w.byQuery[queryWaitKey{id, "Timeout"}]
	// 0.5 s of PgSleep at 10 ms per sample, give or take sampling jitter.
	if got < 0.4 || got > 0.6 {
		t.Errorf("Timeout seconds for queryid %d = %v, want about 0.5 (all: %v)", id, got, w.byQuery)
	}
	if w.byEvent[eventKey{"Timeout", "PgSleep"}] < got {
		t.Errorf("PgSleep total %v is less than the query's %v", w.byEvent[eventKey{"Timeout", "PgSleep"}], got)
	}
}
