//go:build integration

package module

import (
	"context"
	"testing"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/testpg"
)

// TestActivityIntegration holds a lock in an idle transaction, makes a
// second session wait for it, and checks the blocking query is reported
// under the same queryid pg_stat_monitor uses, read as the
// least-privilege role.
func TestActivityIntegration(t *testing.T) {
	ctx := context.Background()
	addr := testpg.Start(t)
	super := testpg.Pool(t, addr, "postgres", "postgres")
	src := PGActivity{testpg.Pool(t, addr, "pgsm_exporter", "postgres")}

	if ok, reason, err := NewActivity(src, 10).Detect(ctx); err != nil || !ok {
		t.Fatalf("Detect = %v, %q, %v; want available", ok, reason, err)
	}

	if _, err := super.Exec(ctx, `CREATE TABLE it_locks (id int PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	holder, err := super.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	const lockSQL = `LOCK TABLE it_locks IN ACCESS EXCLUSIVE MODE`
	if _, err := tx.Exec(ctx, lockSQL); err != nil {
		t.Fatal(err)
	}

	// The waiter blocks until the holder rolls back at the end.
	go func() { _, _ = super.Exec(context.Background(), `SELECT count(*) FROM it_locks`) }()

	var blocks []BlockStat
	deadline := time.Now().Add(20 * time.Second)
	for len(blocks) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no blocked session seen within 20s")
		}
		time.Sleep(200 * time.Millisecond)
		if blocks, err = src.Blocking(ctx); err != nil {
			t.Fatal(err)
		}
	}
	b := blocks[0]
	if b.Blocked != 1 || b.BlockingState != "idle in transaction" || b.MaxWaitSeconds <= 0 {
		t.Errorf("Blocking = %+v, want 1 session blocked by an idle transaction, with a wait time", b)
	}

	// The blocker's query id must be pg_stat_monitor's queryid for the
	// LOCK statement, so the two can be joined.
	var pgsmID int64
	if err := super.QueryRow(ctx, `SELECT queryid FROM pg_stat_monitor WHERE query = $1 LIMIT 1`, lockSQL).Scan(&pgsmID); err != nil {
		t.Fatalf("find LOCK in pg_stat_monitor: %v", err)
	}
	if b.BlockingQueryID != pgsmID {
		t.Errorf("blocking query id %d, pg_stat_monitor queryid %d; want equal", b.BlockingQueryID, pgsmID)
	}

	sessions, err := src.Sessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var waiting int64
	for _, s := range sessions {
		if s.WaitEventType == "Lock" {
			waiting += s.Sessions
		}
	}
	if waiting != 1 {
		t.Errorf("%d sessions waiting on a lock, want 1: %+v", waiting, sessions)
	}
	_ = tx.Rollback(ctx)
}
