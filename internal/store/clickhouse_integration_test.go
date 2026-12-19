//go:build integration

package store

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// TestClickHouse runs as a user with only the documented grants.
func TestClickHouse(t *testing.T) {
	if os.Getenv("PGSM_TEST_PG_MAJOR") != "" {
		t.Skip("does not depend on the PostgreSQL version")
	}
	for _, tag := range []string{"26.3", "26.11"} {
		t.Run(tag, func(t *testing.T) { testClickHouse(t, "clickhouse/clickhouse-server:"+tag) })
	}
}

func testClickHouse(t *testing.T, image string) {
	ctx := context.Background()
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        image,
			Env:          map[string]string{"CLICKHOUSE_USER": "admin", "CLICKHOUSE_PASSWORD": "admin", "CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT": "1"},
			ExposedPorts: []string{"8123/tcp"},
			WaitingFor:   wait.ForHTTP("/ping").WithPort("8123/tcp").WithStartupTimeout(5 * time.Minute),
		},
		Started: true,
	})
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := ctr.PortEndpoint(ctx, "8123/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	admin := func(sql string) string {
		t.Helper()
		resp, err := http.Post(fmt.Sprintf("http://admin:admin@%s/", addr), "text/plain", strings.NewReader(sql))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %s", sql, out)
		}
		return strings.TrimSpace(string(out))
	}
	newStore := func() *ClickHouse {
		c, err := NewClickHouse(fmt.Sprintf("http://writer:wr%%40iter@%s/history", addr))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c
	}
	admin(`CREATE USER writer IDENTIFIED BY 'wr@iter'`)
	c := newStore()
	if err := c.Init(ctx); err == nil {
		t.Error("Init succeeded without any privilege")
	}
	admin(`CREATE DATABASE history`)
	admin(`GRANT SELECT, INSERT, CREATE TABLE, ALTER DELETE ON history.* TO writer`)
	errs := make(chan error)
	for _, s := range []*ClickHouse{c, newStore()} {
		go func() { errs <- s.Init(ctx) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().UTC().Truncate(time.Hour)
	old := now.AddDate(0, 0, -40)
	bounds := []float64{0.001, 1, math.Inf(1)}
	row := func(start time.Time, user string, id, calls int64, ms float64, resp ...int64) collector.QueryStat {
		return collector.QueryStat{Datname: "app", Username: user, QueryID: id, LastBucket: start,
			Calls: calls, ExecTimeMillis: ms, Rows: 2 * calls, SharedBlksHit: 3, SharedBlksRead: 4, Resp: resp}
	}
	const big = math.MinInt64 + 1 // JSON numbers must not lose digits
	batch := Batch{Target: "it's \\ <1>", Bounds: bounds, Stats: []collector.QueryStat{
		row(old, "u", big, 1, 10, 1, 0, 0),
		row(now, "u", big, 5, 125, 4, 1, 0),
		row(now.Add(time.Minute), "u", big, 7, 375, 5, 1, 1),
		row(now.Add(time.Minute), "v", -1, 1, 50, 1, 0, 0),
		row(now.Add(time.Minute), "v", 3, 1, 1), // below the cut; no histogram
		row(now.Add(5*time.Minute), "u", big, 9, 10, 9, 0, 0),
		row(now.Add(10*time.Minute), "u", big, 99, 10, 99, 0, 0), // read by this process
	}, Texts: []collector.QueryText{{Datname: "app", QueryID: big, Query: "SELECT '\\', \"é\"\n<$1>"}}}
	if n, err := c.Write(ctx, batch); err != nil || n != 7 {
		t.Fatalf("write: %d, %v", n, err)
	}
	if got := admin(`SELECT query = 'SELECT \'\\\', "é"\n<$1>' FROM history.query_texts`); got != "1" {
		t.Error("the query text was changed: " + admin(`SELECT query FROM history.query_texts`))
	}
	// After a restart the same buckets are read again, with new ones.
	again := batch
	again.Stats = append(batch.Stats[1:len(batch.Stats):len(batch.Stats)], row(now.Add(11*time.Minute), "u", big, 1, 1, 1, 0, 0))
	if n, err := newStore().Write(ctx, again); err != nil || n != 1 {
		t.Errorf("repeated write: %d new rows, %v; want 1", n, err)
	}
	if got := admin(`SELECT count() FROM history.query_buckets`); got != "8" { // without FINAL
		t.Errorf("%s rows, want 8", got)
	}
	other := Batch{Target: "billing", Bounds: []float64{1, math.Inf(1)}, Stats: []collector.QueryStat{row(now, "u", big, 1000, 1, 1, 0)}}
	if n, err := c.Write(ctx, other); err != nil || n != 1 {
		t.Fatalf("other target: %d, %v", n, err)
	}

	h := History{Target: batch.Target, From: now.Add(-time.Hour), Before: now.Add(10 * time.Minute), PerSlot: 2, Bounds: bounds}
	got, err := c.Load(ctx, h)
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		got[i].LastBucket = got[i].LastBucket.UTC()
	}
	sum := row(now, "u", big, 12, 500, 9, 2, 1)
	sum.SharedBlksHit, sum.SharedBlksRead = 6, 8
	want := []collector.QueryStat{sum, row(now, "v", -1, 1, 50, 1, 0, 0), row(now.Add(5*time.Minute), "u", big, 9, 10, 9, 0, 0)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("loaded\n%+v\nwant\n%+v", got, want)
	}
	h.Bounds = []float64{5, math.Inf(1)}
	if got, err = c.Load(ctx, h); err != nil || len(got) != 3 || got[0].Resp != nil || got[0].Calls != 12 {
		t.Errorf("other bounds: %+v, %v", got, err)
	}

	admin(`INSERT INTO history.query_texts VALUES ('x', 'app', 2, 'SELECT 2', now() - INTERVAL 31 DAY)`)
	for range 2 {
		if err := c.Expire(ctx, now.AddDate(0, 0, -30)); err != nil {
			t.Fatal(err)
		}
	}
	if got := admin(`SELECT (SELECT count() FROM history.query_buckets), (SELECT count() FROM history.query_texts FINAL)`); got != "8\t1" {
		t.Errorf("after expiry: %s rows and texts, want 8 and 1", got)
	}

	// Somebody dropped a table: Init brings it back.
	admin(`DROP TABLE history.query_buckets`)
	if _, err := c.Write(ctx, batch); err == nil {
		t.Error("writing without the table succeeded")
	}
	if err := c.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Write(ctx, batch); err != nil || n != 7 {
		t.Errorf("after recreating the table: %d, %v", n, err)
	}
}
