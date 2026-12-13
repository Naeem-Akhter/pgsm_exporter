//go:build integration

package indexadvisor

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/testpg"
)

func dsn(addr, user string) string {
	return "postgres://" + user + ":" + user + "@" + addr + "/postgres"
}

func newAdvisor(t *testing.T, addr, user string) *Advisor {
	t.Helper()
	a, err := New(dsn(addr, user), 10*time.Second, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func serverVersion(t *testing.T, pool *pgxpool.Pool) (v int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT current_setting('server_version_num')::int`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestSuggest runs the advisor on a real server: its SQL, the plan's
// shape and hypopg's behaviour are what can break.
func TestSuggest(t *testing.T) {
	addr := testpg.Start(t)
	ctx := context.Background()
	pool := testpg.Pool(t, addr, "postgres", "postgres")
	for _, sql := range []string{
		`CREATE SCHEMA shop`,
		// Customers are scattered over the table; every status is common.
		`CREATE TABLE shop.orders AS SELECT i AS id, (i * 7919) % 5000 AS customer_id,
		   (ARRAY['open','paid','sent'])[1 + i % 3]::varchar(10) AS status,
		   (i * 7907) % 40000 AS "Ref No", repeat('x', 100) AS note
		 FROM generate_series(1, 50000) i`,
		`CREATE TABLE shop.events (id int, kind int) PARTITION BY RANGE (id)`,
		`CREATE TABLE shop.events_1 PARTITION OF shop.events FOR VALUES FROM (0) TO (100000)`,
		`INSERT INTO shop.events SELECT i, i % 1000 FROM generate_series(1, 50000) i`,
		`CREATE TABLE shop.secret (id int)`,
		`ANALYZE`,
		`CREATE ROLE limited LOGIN PASSWORD 'limited'`,
		`GRANT USAGE ON SCHEMA shop TO limited`,
		`GRANT SELECT ON shop.orders TO limited`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	query := func(text string, relations ...string) collector.QueryInfo {
		return collector.QueryInfo{QueryID: 42, Query: text, Command: "SELECT", Databases: []string{"postgres"}, Relations: relations}
	}
	a := newAdvisor(t, addr, "pgsm_index_advisor")

	if v := serverVersion(t, pool); v < minVersion {
		_, err := a.Suggest(ctx, query(`SELECT 1`))
		var u UnavailableError
		if !errors.As(err, &u) || !strings.Contains(err.Error(), "needs PostgreSQL 16 or later") {
			t.Fatalf("on PostgreSQL %d: %v", v, err)
		}
		return
	}

	for _, tc := range []struct {
		name    string
		query   collector.QueryInfo
		status  string
		columns []string
	}{
		// The table is not on the default search_path: its schema comes
		// from the relations pg_stat_monitor recorded.
		{"selective column", query(`SELECT count(*) FROM orders WHERE customer_id = $1 AND status = $2`, "shop.orders"),
			Suggested, []string{"customer_id"}},
		{"alias and quoted column", query(`SELECT * FROM shop.orders o WHERE o."Ref No" = $1 /*route='/x'*/`), Suggested, []string{"Ref No"}},
		{"literal values", query(`SELECT * FROM shop.orders WHERE customer_id = 17`), Suggested, []string{"customer_id"}},
		{"unselective column", query(`SELECT * FROM shop.orders WHERE status = $1`), NoImprovement, nil},
		{"no filter", query(`SELECT count(*) FROM shop.orders`), NoCandidate, nil},
		{"only <>", query(`SELECT count(*) FROM shop.orders WHERE customer_id <> $1`), NoCandidate, nil},
		{"partitioned", query(`SELECT * FROM shop.events WHERE kind = $1`), NoCandidate, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := a.Suggest(ctx, tc.query)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != tc.status {
				t.Fatalf("status %s, want %s: %+v", res.Status, tc.status, res)
			}
			if tc.columns == nil {
				return
			}
			if !reflect.DeepEqual(res.Index.Columns, tc.columns) || res.CostAfter >= res.CostBefore || res.Index.SizeBytes <= 0 {
				t.Errorf("got %+v, index %+v, want columns %v", res, res.Index, tc.columns)
			}
			if tc.name == "selective column" && res.Index.DDL != "CREATE INDEX CONCURRENTLY ON shop.orders (customer_id)" {
				t.Errorf("DDL: %s", res.Index.DDL)
			}
			// The statement must be valid as given.
			if _, err := pool.Exec(ctx, strings.Replace(res.Index.DDL, "CONCURRENTLY ", "", 1)); err != nil {
				t.Errorf("%s: %v", res.Index.DDL, err)
			}
			if _, err := pool.Exec(ctx, `DO $$ DECLARE i regclass; BEGIN FOR i IN SELECT indexrelid FROM pg_index WHERE indrelid = 'shop.orders'::regclass LOOP EXECUTE 'DROP INDEX ' || i; END LOOP; END $$`); err != nil {
				t.Fatal(err)
			}
		})
	}

	var unavailable UnavailableError
	var bad QueryError
	for _, tc := range []struct {
		name  string
		a     *Advisor
		query collector.QueryInfo
		as    any
		want  string
	}{
		{"not a select", a, collector.QueryInfo{Query: "DELETE FROM shop.orders", Command: "DELETE", Databases: []string{"postgres"}}, &bad, "only SELECT"},
		{"cut off", a, query(`SELECT * FROM shop.orders WHERE`), &bad, "cannot parse"},
		// The stored text must not be able to smuggle in a statement.
		{"two statements", a, query(`SELECT 1; DROP TABLE shop.orders`), &bad, "cannot parse"},
		{"two statements, commit first", a, query(`SELECT 1; COMMIT; DROP TABLE shop.orders`), &bad, "cannot parse"},
		{"no privilege", newAdvisor(t, addr, "limited"), query(`SELECT * FROM shop.secret WHERE id = $1`), &bad, "may not read"},
		{"superuser", newAdvisor(t, addr, "postgres"), query(`SELECT 1`), &unavailable, "superuser"},
		{"database without hypopg", a, collector.QueryInfo{Query: "SELECT 1", Command: "SELECT", Databases: []string{"template1"}}, &unavailable, "CREATE EXTENSION hypopg"},
		{"no such database", a, collector.QueryInfo{Query: "SELECT 1", Command: "SELECT", Databases: []string{"gone"}}, &unavailable, "cannot connect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.a.Suggest(ctx, tc.query)
			if !errors.As(err, tc.as) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %T %v, want %q", err, err, tc.want)
			}
		})
	}

	// SELECT on the tables is enough; the role needs nothing else.
	if res, err := newAdvisor(t, addr, "limited").Suggest(ctx, query(`SELECT * FROM shop.orders WHERE customer_id = $1`)); err != nil || res.Status != Suggested {
		t.Errorf("limited role: %+v, %v", res, err)
	}
	// Nothing was created.
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_index WHERE indrelid = 'shop.orders'::regclass`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d indexes on shop.orders, %v", n, err)
	}

	// A table locked by a migration: give up instead of queueing.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE shop.orders`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = a.Suggest(ctx, query(`SELECT * FROM shop.orders WHERE customer_id = $1`))
	if !errors.As(err, &unavailable) || time.Since(start) > 5*time.Second {
		t.Errorf("locked table: %v after %s", err, time.Since(start))
	}
}
