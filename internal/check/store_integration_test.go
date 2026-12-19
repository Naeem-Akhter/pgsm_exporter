//go:build integration

package check

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/testpg"
)

func TestStore(t *testing.T) {
	ctx := context.Background()
	addr := testpg.Start(t)
	admin := testpg.Pool(t, addr, "postgres", "postgres")
	exec := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE ROLE writer LOGIN PASSWORD 'writer'`)
	dsn := fmt.Sprintf("postgres://writer:writer@%s/postgres", addr)

	// Each step fixes what the one before it reported.
	for _, tt := range []struct{ name, sql, dsn, want string }{
		{"wrong password", "", fmt.Sprintf("postgres://writer:wr0ng@%s/postgres", addr), "correct the user or password"},
		{"no schema", "", dsn, `CREATE SCHEMA pgsm AUTHORIZATION "writer";`},
		{"someone else's schema", `CREATE SCHEMA pgsm`, dsn, `ALTER SCHEMA pgsm OWNER TO "writer";`},
		{"ready", `ALTER SCHEMA pgsm OWNER TO writer`, dsn, "ok    the exporter will create the history tables"},
		{"someone else's tables", `CREATE TABLE pgsm.query_buckets ()`, dsn, "WARN  role writer cannot write to the history tables"},
		{"tables", `ALTER TABLE pgsm.query_buckets OWNER TO writer`, dsn, "ok    the history tables exist"},
	} {
		if tt.sql != "" {
			exec(tt.sql)
		}
		findings := Store(ctx, tt.dsn, 5*time.Second)
		var b strings.Builder
		if err := Print(&b, "", findings); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), tt.want) {
			t.Errorf("%s: no %q in\n%s", tt.name, tt.want, b.String())
		}
		if Failed(findings) {
			t.Errorf("%s: a store problem must not fail the check:\n%s", tt.name, b.String())
		}
	}
}

func TestClickHouseStore(t *testing.T) {
	if os.Getenv("PGSM_TEST_PG_MAJOR") != "" {
		t.Skip("does not depend on the PostgreSQL version")
	}
	ctx := context.Background()
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "clickhouse/clickhouse-server:26.11",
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
	for _, tt := range []struct{ name, sql, user, want string }{
		{"wrong password", "CREATE USER writer IDENTIFIED BY 'writer'", "writer:wr0ng", "Check the user and password"},
		{"no grants", "", "writer:writer", `GRANT SELECT, INSERT, ALTER DELETE, CREATE TABLE ON pgsm.* TO "writer";`},
		{"grants", `GRANT SELECT, INSERT, ALTER DELETE, CREATE TABLE ON pgsm.* TO "writer"`, "writer:writer", "ok    the exporter will create the history tables"},
	} {
		if tt.sql != "" {
			resp, err := http.Post("http://admin:admin@"+addr, "text/plain", strings.NewReader(tt.sql))
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: %s", tt.sql, resp.Status)
			}
		}
		findings := ClickHouseStore(ctx, fmt.Sprintf("http://%s@%s", tt.user, addr), 10*time.Second)
		var b strings.Builder
		if err := Print(&b, "", findings); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), tt.want) || Failed(findings) {
			t.Errorf("%s: no %q in\n%s", tt.name, tt.want, b.String())
		}
	}
}
