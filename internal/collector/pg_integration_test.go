//go:build integration

// Integration tests: run the real SQL against PostgreSQL + pg_stat_monitor
// in a throwaway container built from docker/postgres. Needs Docker.
//
//	go test -tags integration ./...
//
// The build tag above keeps this file out of a plain "go test ./...".
package collector

import (
	"context"
	"fmt"
	"math"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// startPostgres builds and starts the docker/postgres image and returns
// its host:port. The container is removed when the test ends.
func startPostgres(t *testing.T) string {
	t.Helper()
	ctx := context.Background()

	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			FromDockerfile: testcontainers.FromDockerfile{
				Context: "../../docker/postgres",
				// A fixed name plus KeepImage reuses one image across runs
				// instead of leaving a new randomly named one each time.
				Repo:      "pgsm-exporter-it-postgres",
				Tag:       "latest",
				KeepImage: true,
			},
			Env: map[string]string{"POSTGRES_PASSWORD": "postgres"},
			Cmd: []string{"postgres",
				"-c", "shared_preload_libraries=pg_stat_monitor",
				// 1-second buckets, so completed buckets appear quickly.
				"-c", "pg_stat_monitor.pgsm_bucket_time=1",
			},
			ExposedPorts: []string{"5432/tcp"},
			// The image's entrypoint starts Postgres twice: once to run
			// init.sql, then for real. Wait for the second start.
			WaitingFor: wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(5 * time.Minute),
		},
		Started: true,
	})
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start container: %v", err)
	}

	host, err := ctr.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort(host, port.Port())
}

// newPool connects as user (password = user name, as in init.sql).
func newPool(t *testing.T, addr, user, db string) *pgxpool.Pool {
	t.Helper()
	dsn := fmt.Sprintf("postgres://%s:%s@%s/%s", user, user, addr, db)
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// workloadSQL is a recognizable query for the tests to count.
const workloadSQL = "SELECT $1::int AS pgsm_it"

// runWorkload executes workloadSQL n times.
func runWorkload(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	for i := range n {
		if _, err := pool.Exec(context.Background(), workloadSQL, i); err != nil {
			t.Fatal(err)
		}
	}
}

// workloadQueryID returns the queryid pg_stat_monitor gave workloadSQL.
func workloadQueryID(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(context.Background(),
		`SELECT queryid FROM pg_stat_monitor WHERE query = $1 LIMIT 1`, workloadSQL).Scan(&id)
	if err != nil {
		t.Fatalf("find workload queryid: %v", err)
	}
	return id
}

// eventually retries check every 500ms until it returns true or 30s pass.
// The checks themselves are database activity, which makes
// pg_stat_monitor move on to a new bucket and mark the old one done.
func eventually(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 30s")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func TestIntegration(t *testing.T) {
	ctx := context.Background()
	addr := startPostgres(t) // shared by the subtests: starting it is slow
	super := newPool(t, addr, "postgres", "postgres")
	// Read as the least-privilege role from init.sql, like in production.
	src := PGSource{Pool: newPool(t, addr, "pgsm_exporter", "postgres")}

	t.Run("version", func(t *testing.T) {
		v, err := src.PGSMVersion(ctx)
		if err != nil || v == "" {
			t.Fatalf("PGSMVersion = %q, %v; want a version, nil", v, err)
		}
	})

	t.Run("bucket config", func(t *testing.T) {
		cfg, err := src.BucketConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// startPostgres sets 1-second buckets; 10 is the default count.
		if cfg.Duration != time.Second || cfg.MaxBuckets != 10 || cfg.PlanCapture || cfg.CommentsCapture || cfg.Now.IsZero() {
			t.Errorf("BucketConfig = %+v, want 1s, 10 buckets, no plan or comment capture and a time", cfg)
		}
	})

	// With 10 one-second buckets, a 15-second pause between scrapes lets
	// pg_stat_monitor overwrite buckets before they are read.
	t.Run("missed buckets", func(t *testing.T) {
		c := New(src, testConfig, quietLogger)
		testutil.CollectAndCount(c)
		if got := testutil.ToFloat64(c.missed); got != 0 {
			t.Fatalf("missed after first scrape = %v, want 0", got)
		}
		time.Sleep(15 * time.Second)
		testutil.CollectAndCount(c)
		// 15 buckets completed, at most 9 retained: at least 5 missed
		// (one less if the scrapes fall unluckily on bucket edges).
		if got := testutil.ToFloat64(c.missed); got < 5 || got > 7 {
			t.Errorf("missed = %v, want about 6", got)
		}
	})

	t.Run("extension missing", func(t *testing.T) {
		if _, err := super.Exec(ctx, "CREATE DATABASE noext"); err != nil {
			t.Fatal(err)
		}
		noext := PGSource{Pool: newPool(t, addr, "pgsm_exporter", "noext")}
		v, err := noext.PGSMVersion(ctx)
		if err != nil || v != "" {
			t.Fatalf("PGSMVersion = %q, %v; want \"\", nil", v, err)
		}
	})

	// Reads incrementally, as the Collector does: each call asks only for
	// buckets newer than the last one seen. Every call must be counted
	// exactly once, including calls made between two reads. Reading a
	// still-open bucket would lose those calls, and the total would
	// never reach n.
	t.Run("incremental reads count every call once", func(t *testing.T) {
		const n = 40
		runWorkload(t, super, n/2)
		id := workloadQueryID(t, super)

		var total int64
		var after time.Time
		// read is a closure: it updates total and after in place.
		read := func() {
			stats, err := src.CompletedBuckets(ctx, after)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range stats {
				if s.QueryID == id {
					total += s.Calls
				}
				if s.LastBucket.After(after) {
					after = s.LastBucket
				}
			}
		}

		read()
		runWorkload(t, super, n/2)
		eventually(t, func() bool {
			read()
			if total > n {
				t.Fatalf("counted %d calls, want %d: some were counted twice", total, n)
			}
			return total == n
		})
	})

	// The histogram must have one count per call, in as many ranges as
	// range() describes, so _count matches the calls counter.
	t.Run("latency histogram", func(t *testing.T) {
		bounds, err := src.HistogramBounds(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(bounds) < 2 || !math.IsInf(bounds[len(bounds)-1], 1) {
			t.Fatalf("bounds = %v, want several ending in +Inf", bounds)
		}
		runWorkload(t, super, 5)
		id := workloadQueryID(t, super)
		var calls, inRanges int64
		eventually(t, func() bool {
			stats, err := src.CompletedBuckets(ctx, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			calls, inRanges = 0, 0
			for _, s := range stats {
				if s.QueryID != id {
					continue
				}
				if len(s.Resp) != len(bounds) {
					t.Fatalf("%d ranges, want %d", len(s.Resp), len(bounds))
				}
				calls += s.Calls
				for _, n := range s.Resp {
					inRanges += n
				}
			}
			return calls > 0
		})
		if inRanges != calls {
			t.Errorf("histogram holds %d calls, calls = %d", inRanges, calls)
		}
	})

	t.Run("errors", func(t *testing.T) {
		const n = 3
		for range n {
			if _, err := super.Exec(ctx, "SELECT 1/0 AS pgsm_it_error"); err == nil {
				t.Fatal("division by zero succeeded")
			}
		}
		eventually(t, func() bool {
			errs, err := src.CompletedErrors(ctx, time.Time{}, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			var got int64
			for _, e := range errs {
				if e.SQLCode == "22012" {
					got += e.Count
				}
			}
			if got > n {
				t.Fatalf("counted %d division-by-zero errors, want %d", got, n)
			}
			return got == n
		})
	})

	// pgsm_enable_query_plan can be set per session. Force a plan change
	// for one query and check both plans come back, under one shape each.
	t.Run("plans", func(t *testing.T) {
		conn, err := super.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		exec := func(sql string, args ...any) {
			t.Helper()
			if _, err := conn.Exec(ctx, sql, args...); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}
		exec(`CREATE TABLE pgsm_it_plans AS SELECT g AS id FROM generate_series(1, 10000) g`)
		exec(`CREATE INDEX ON pgsm_it_plans (id)`)
		exec(`ANALYZE pgsm_it_plans`)
		exec(`SET pg_stat_monitor.pgsm_enable_query_plan = on`)
		const q = `SELECT id FROM pgsm_it_plans WHERE id = $1`
		for i := range 3 {
			exec(q, i) // index scan, different constants
		}
		exec(`SET enable_indexscan = off`)
		exec(`SET enable_bitmapscan = off`)
		exec(q, 4) // sequential scan

		eventually(t, func() bool {
			plans, err := src.CompletedPlans(ctx, time.Time{}, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			shapes := map[uint64]int64{}
			for _, p := range plans {
				if strings.Contains(p.Plan, "pgsm_it_plans") {
					shapes[planShape(p.Plan)] += p.Calls
				}
			}
			return len(shapes) == 2
		})
	})

	// sqlcommenter tags reach the comments column when
	// pgsm_extract_comments is on (settable per session).
	t.Run("workload", func(t *testing.T) {
		conn, err := super.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		for _, sql := range []string{
			`SET pg_stat_monitor.pgsm_extract_comments = on`,
			`SET application_name = 'pgsm-it-app'`,
		} {
			if _, err := conn.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
		const n = 4
		for i := range n {
			if _, err := conn.Exec(ctx, `SELECT $1::int /*route='%2Fpgsm-it',controller='it'*/`, i); err != nil {
				t.Fatal(err)
			}
		}
		w := newWorkloadTotals([]GroupField{{Label: "application_name"}, {Label: "route", CommentKey: "route"}}, 10)
		eventually(t, func() bool {
			stats, err := src.CompletedWorkload(ctx, time.Time{}, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			w = newWorkloadTotals(w.fields, w.limit)
			w.add(stats)
			for _, s := range w.series() {
				if s.labels[1] == "pgsm-it-app" && s.labels[2] == "/pgsm-it" {
					if s.stat.Calls > n {
						t.Fatalf("counted %d calls, want %d", s.stat.Calls, n)
					}
					return s.stat.Calls == n
				}
			}
			return false
		})
	})

	t.Run("query info", func(t *testing.T) {
		runWorkload(t, super, 1)
		id := workloadQueryID(t, super)
		info, found, err := src.QueryInfo(ctx, id)
		if err != nil || !found {
			t.Fatalf("QueryInfo(%d) = found %v, %v; want found", id, found, err)
		}
		if info.Query != workloadSQL || info.Command != "SELECT" ||
			!slices.Contains(info.Databases, "postgres") || !slices.Contains(info.Users, "postgres") {
			t.Errorf("QueryInfo = %+v", info)
		}
		if _, found, err := src.QueryInfo(ctx, 12345); err != nil || found {
			t.Errorf("unknown queryid: found %v, %v; want not found, nil", found, err)
		}
	})

	t.Run("collector end to end", func(t *testing.T) {
		c := New(src, testConfig, quietLogger)
		runWorkload(t, super, 10)

		// Scrape until per-query counters appear.
		eventually(t, func() bool {
			return testutil.CollectAndCount(c, "pg_stat_monitor_query_calls_total") > 0
		})

		want := `
# HELP pg_up Whether the last scrape could reach PostgreSQL (1 = yes, 0 = no).
# TYPE pg_up gauge
pg_up 1
# HELP pg_stat_monitor_installed Whether the pg_stat_monitor extension is installed in the connected database.
# TYPE pg_stat_monitor_installed gauge
pg_stat_monitor_installed 1
# HELP pgsm_exporter_scrape_errors_total Scrape errors, by the stage that failed.
# TYPE pgsm_exporter_scrape_errors_total counter
pgsm_exporter_scrape_errors_total{stage="buckets"} 0
pgsm_exporter_scrape_errors_total{stage="ping"} 0
pgsm_exporter_scrape_errors_total{stage="settings"} 0
pgsm_exporter_scrape_errors_total{stage="version"} 0
`
		if err := testutil.CollectAndCompare(c, strings.NewReader(want), metricNames(want)...); err != nil {
			t.Error(err)
		}
	})
}
