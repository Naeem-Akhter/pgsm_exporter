//go:build integration

package store

import (
	"context"
	"fmt"
	"math"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

func startPostgres(t *testing.T, image string) string {
	t.Helper()
	ctx := context.Background()
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			Env:          map[string]string{"POSTGRES_PASSWORD": "postgres"},
			ExposedPorts: []string{"5432/tcp"},
			WaitingFor: wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(5 * time.Minute),
		},
		Started: true,
	})
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := ctr.PortEndpoint(ctx, "5432/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	return addr
}

func pool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// TestPostgres runs the same checks on plain PostgreSQL and on both
// editions of TimescaleDB, as a role that only owns the schema.
func TestPostgres(t *testing.T) {
	major := os.Getenv("PGSM_TEST_PG_MAJOR")
	images := []struct {
		name, image string
		hypertable  bool
		compressed  bool
	}{
		{"plain", "postgres:18", false, false},
		{"timescale", "timescale/timescaledb:2.32.3-pg18", true, true},
		{"timescale-apache", "timescale/timescaledb:2.32.3-pg18-oss", true, false},
	}
	if major != "" { // the compatibility matrix: TimescaleDB is tested once
		images = images[:1]
		images[0].image = "postgres:" + major
	}
	for _, tt := range images {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			addr := startPostgres(t, tt.image)
			admin := pool(t, fmt.Sprintf("postgres://postgres:postgres@%s/postgres", addr))
			for _, q := range []string{`CREATE ROLE history LOGIN PASSWORD 'history'`, `CREATE SCHEMA pgsm AUTHORIZATION history`} {
				if _, err := admin.Exec(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			newStore := func() *Postgres {
				p, err := NewPostgres(fmt.Sprintf("postgres://history:history@%s/postgres", addr), quiet)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(p.Close)
				return p
			}
			p := newStore()
			// Two exporters starting at once, then a restart.
			errs := make(chan error)
			for _, s := range []*Postgres{p, newStore()} {
				go func() { errs <- s.Init(ctx) }()
			}
			for range 2 {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
			if err := p.Init(ctx); err != nil {
				t.Fatal(err)
			}
			if p.hypertable != tt.hypertable {
				t.Errorf("hypertable = %v, want %v", p.hypertable, tt.hypertable)
			}
			if tt.hypertable {
				var policies int
				if err := admin.QueryRow(ctx, `SELECT count(*) FROM timescaledb_information.jobs
					WHERE hypertable_schema = 'pgsm' AND hypertable_name = 'query_buckets'`).Scan(&policies); err != nil {
					t.Fatal(err)
				}
				if (policies > 0) != tt.compressed {
					t.Errorf("%d policies, want compression: %v", policies, tt.compressed)
				}
			}

			now := time.Now().UTC().Truncate(time.Hour)
			old := now.AddDate(0, 0, -40)
			bounds := []float64{0.001, 1, math.Inf(1)}
			row := func(start time.Time, user string, id, calls int64, ms float64, resp ...int64) collector.QueryStat {
				return collector.QueryStat{Datname: "app", Username: user, QueryID: id, LastBucket: start,
					Calls: calls, ExecTimeMillis: ms, Rows: 2 * calls, SharedBlksHit: 3, SharedBlksRead: 4, Resp: resp}
			}
			batch := Batch{Target: "orders", Bounds: bounds, Stats: []collector.QueryStat{
				row(old, "u", 1, 1, 10, 1, 0, 0),
				row(now, "u", 1, 5, 100, 4, 1, 0),
				row(now.Add(time.Minute), "u", 1, 7, 300, 5, 1, 1),
				row(now.Add(time.Minute), "v", -1, 1, 50, 1, 0, 0),
				row(now.Add(time.Minute), "v", 3, 1, 1), // below the cut; no histogram
				row(now.Add(5*time.Minute), "u", 1, 9, 10, 9, 0, 0),
				row(now.Add(10*time.Minute), "u", 1, 99, 10, 99, 0, 0), // read by this process
			}, Texts: []collector.QueryText{{Datname: "app", QueryID: 1, Query: "SELECT $1"}}}
			for i, want := range []int64{7, 0} { // the second time changes nothing
				n, err := p.Write(ctx, batch)
				if err != nil || n != want {
					t.Fatalf("write %d: %d new rows, %v; want %d", i, n, err, want)
				}
			}
			// The same query of another server, with other histogram settings.
			other := Batch{Target: "billing", Bounds: []float64{1, math.Inf(1)}, Stats: []collector.QueryStat{row(now, "u", 1, 1000, 1, 1, 0)}}
			if _, err := p.Write(ctx, other); err != nil {
				t.Fatal(err)
			}

			h := History{Target: "orders", From: now.Add(-time.Hour), Before: now.Add(10 * time.Minute), PerSlot: 2, Bounds: bounds}
			got, err := p.Load(ctx, h)
			if err != nil {
				t.Fatal(err)
			}
			for i := range got {
				got[i].LastBucket = got[i].LastBucket.UTC()
			}
			sum := row(now, "u", 1, 12, 400, 9, 2, 1)
			sum.SharedBlksHit, sum.SharedBlksRead = 6, 8
			want := []collector.QueryStat{sum, row(now, "v", -1, 1, 50, 1, 0, 0), row(now.Add(5*time.Minute), "u", 1, 9, 10, 9, 0, 0)}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("loaded\n%+v\nwant\n%+v", got, want)
			}
			// Counts made under other bounds are not comparable.
			h.Bounds = []float64{5, math.Inf(1)}
			if got, err = p.Load(ctx, h); err != nil || len(got) != 3 || got[0].Resp != nil || got[0].Calls != 12 {
				t.Errorf("other bounds: %+v, %v", got, err)
			}

			if _, err := admin.Exec(ctx, `UPDATE pgsm.query_texts SET last_seen = now() - interval '31 days'`); err != nil {
				t.Fatal(err)
			}
			if err := p.Expire(ctx, now.AddDate(0, 0, -30)); err != nil {
				t.Fatal(err)
			}
			var rows, texts int
			if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM pgsm.query_buckets), (SELECT count(*) FROM pgsm.query_texts)`).Scan(&rows, &texts); err != nil {
				t.Fatal(err)
			}
			if rows != 7 || texts != 0 {
				t.Errorf("after expiry: %d rows and %d texts, want 7 and 0", rows, texts)
			}

			if tt.compressed {
				// A late or repeated write into a compressed chunk.
				var job int
				if err := admin.QueryRow(ctx, `SELECT job_id FROM timescaledb_information.jobs WHERE hypertable_name = 'query_buckets'`).Scan(&job); err != nil {
					t.Fatal(err)
				}
				if _, err := admin.Exec(ctx, fmt.Sprintf(`CALL run_job(%d)`, job)); err != nil {
					t.Fatal(err)
				}
				late := Batch{Target: "orders", Bounds: bounds, Stats: []collector.QueryStat{
					row(now.AddDate(0, 0, -10), "u", 1, 1, 1, 1, 0, 0)}}
				if n, err := p.Write(ctx, late); err != nil || n != 1 {
					t.Fatalf("late write: %d, %v", n, err)
				}
				if _, err := admin.Exec(ctx, `SELECT compress_chunk(c) FROM show_chunks('pgsm.query_buckets') c`); err != nil {
					t.Fatal(err)
				}
				if n, err := p.Write(ctx, late); err != nil || n != 0 {
					t.Errorf("repeated write into a compressed chunk: %d new rows, %v", n, err)
				}
			}

			// Somebody dropped the tables: Init brings them back.
			if _, err := admin.Exec(ctx, `DROP TABLE pgsm.query_buckets, pgsm.query_texts, pgsm.latency_bounds`); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Write(ctx, batch); err == nil {
				t.Error("writing without tables succeeded")
			}
			if err := p.Init(ctx); err != nil {
				t.Fatal(err)
			}
			if n, err := p.Write(ctx, batch); err != nil || n != 7 {
				t.Errorf("after recreating the tables: %d, %v", n, err)
			}
		})
	}
}

// Without the right to create the schema, Init says so.
func TestPostgresNoPrivilege(t *testing.T) {
	ctx := context.Background()
	addr := startPostgres(t, "postgres:18")
	admin := pool(t, fmt.Sprintf("postgres://postgres:postgres@%s/postgres", addr))
	if _, err := admin.Exec(ctx, `CREATE ROLE history LOGIN PASSWORD 'history'`); err != nil {
		t.Fatal(err)
	}
	p, err := NewPostgres(fmt.Sprintf("postgres://history:history@%s/postgres", addr), quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Init(ctx); err == nil {
		t.Error("Init succeeded without the privilege to create a schema")
	}
}
