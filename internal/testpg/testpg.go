//go:build integration

// Package testpg starts PostgreSQL with pg_stat_monitor for integration
// tests, from the docker/postgres image. Needs Docker.
package testpg

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Versions under test. CI's compatibility matrix sets these; the
// defaults are the Dockerfile's.
var (
	pgMajor     = os.Getenv("PGSM_TEST_PG_MAJOR")
	pgsmVersion = os.Getenv("PGSM_TEST_PGSM_VERSION")
)

// Start builds and starts the docker/postgres image with pg_stat_monitor
// preloaded and returns its host:port. args are extra postgres -c
// settings, e.g. "pg_stat_monitor.pgsm_bucket_time=1". The container is
// removed when the test ends.
func Start(t *testing.T, args ...string) string {
	t.Helper()
	ctx := context.Background()

	// The image's build context, found from this file's location so
	// tests in any package can use it.
	_, here, _, _ := runtime.Caller(0)
	buildDir := filepath.Join(filepath.Dir(here), "..", "..", "docker", "postgres")

	cmd := []string{"postgres", "-c", "shared_preload_libraries=pg_stat_monitor"}
	for _, a := range args {
		cmd = append(cmd, "-c", a)
	}
	// One image per version pair; a fixed name plus KeepImage reuses it
	// across runs instead of leaving a new randomly named one each time.
	tag := "latest"
	buildArgs := map[string]*string{}
	if pgMajor != "" || pgsmVersion != "" {
		tag = fmt.Sprintf("pg%s-pgsm%s", pgMajor, pgsmVersion)
	}
	if pgMajor != "" {
		buildArgs["PG_MAJOR"] = &pgMajor
	}
	if pgsmVersion != "" {
		buildArgs["PGSM_VERSION"] = &pgsmVersion
	}
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			FromDockerfile: testcontainers.FromDockerfile{
				Context:   buildDir,
				BuildArgs: buildArgs,
				Repo:      "pgsm-exporter-it-postgres",
				Tag:       tag,
				KeepImage: true,
			},
			Env:          map[string]string{"POSTGRES_PASSWORD": "postgres"},
			Cmd:          cmd,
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

// Pool connects as user (password = user name, as in init.sql).
func Pool(t *testing.T, addr, user, db string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), fmt.Sprintf("postgres://%s:%s@%s/%s", user, user, addr, db))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
