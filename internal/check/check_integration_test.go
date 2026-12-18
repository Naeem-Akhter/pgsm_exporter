//go:build integration

package check

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/indexadvisor"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/testpg"
)

// TestRun breaks a working setup in the ways users do, and expects the
// problem and its fix to be named.
func TestRun(t *testing.T) {
	ctx := context.Background()
	addr := testpg.Start(t)
	super := testpg.Pool(t, addr, "postgres", "postgres")
	for _, sql := range []string{
		`CREATE ROLE weak LOGIN PASSWORD 'weak'`,
		`CREATE DATABASE other`,
		`CREATE DATABASE hidden`,
	} {
		if _, err := super.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := testpg.Pool(t, addr, "postgres", "hidden").Exec(ctx,
		`CREATE SCHEMA mon; CREATE EXTENSION pg_stat_monitor SCHEMA mon`); err != nil {
		t.Fatal(err)
	}
	opts := Options{Timeout: 5 * time.Second, RefreshInterval: time.Minute}
	grouped := opts
	grouped.Groups = []collector.GroupField{{Label: "route", CommentKey: "route"}}
	short := opts
	short.RefreshInterval = 9 * time.Minute

	wrongPassword, err := pgxpool.New(ctx, fmt.Sprintf("postgres://pgsm_exporter:wr0ng@%s/postgres", addr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wrongPassword.Close)

	for _, tt := range []struct {
		name   string
		pool   *pgxpool.Pool
		opts   Options
		failed bool
		want   []string
	}{
		{"working", testpg.Pool(t, addr, "pgsm_exporter", "postgres"), opts, false,
			[]string{"ok    connected to PostgreSQL", "ok    pg_stat_monitor ", "ok    10 buckets of 1m0s", "can see every user's queries"}},
		{"no privileges", testpg.Pool(t, addr, "weak", "postgres"), opts, true,
			[]string{"FAIL  role weak sees only its own queries", `GRANT pg_read_all_stats TO "weak";`}},
		{"superuser", super, opts, false, []string{"WARN  role postgres is a superuser"}},
		{"no extension", testpg.Pool(t, addr, "pgsm_exporter", "other"), opts, true,
			[]string{"FAIL  the pg_stat_monitor extension is not created in database other", "CREATE EXTENSION pg_stat_monitor;"}},
		{"extension out of reach", testpg.Pool(t, addr, "pgsm_exporter", "hidden"), opts, true,
			[]string{"which is in schema mon", `GRANT USAGE ON SCHEMA "mon" TO "pgsm_exporter";`}},
		{"no database", testpg.Pool(t, addr, "pgsm_exporter", "nope"), opts, true,
			[]string{"FAIL  cannot connect", "correct the database name"}},
		{"wrong password", wrongPassword, opts, true, []string{"correct the user or password"}},
		{"comments off", testpg.Pool(t, addr, "pgsm_exporter", "postgres"), grouped, false,
			[]string{"WARN  grouping by comment.route finds nothing", "pgsm_extract_comments = 'on'"}},
		{"short history", testpg.Pool(t, addr, "pgsm_exporter", "postgres"), short, false,
			[]string{"WARN  10 buckets of 1m0s", "lower --pgsm.refresh-interval to 5m0s"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings := Run(ctx, tt.pool, tt.opts)
			var b strings.Builder
			if err := Print(&b, "", findings); err != nil {
				t.Fatal(err)
			}
			if Failed(findings) != tt.failed {
				t.Errorf("failed = %v, want %v", !tt.failed, tt.failed)
			}
			for _, want := range tt.want {
				if !strings.Contains(b.String(), want) {
					t.Errorf("no %q", want)
				}
			}
			if strings.Contains(b.String(), "wr0ng") {
				t.Error("the password was printed")
			}
			if t.Failed() {
				t.Log("\n" + b.String())
			}
		})
	}

	// The schema fix that "extension out of reach" prints works.
	t.Run("schema fix", func(t *testing.T) {
		if _, err := testpg.Pool(t, addr, "postgres", "hidden").Exec(ctx,
			`GRANT USAGE ON SCHEMA "mon" TO "pgsm_exporter"; ALTER ROLE "pgsm_exporter" SET search_path = "mon", public`); err != nil {
			t.Fatal(err)
		}
		if f := Run(ctx, testpg.Pool(t, addr, "pgsm_exporter", "hidden"), opts); Failed(f) {
			t.Errorf("still failing: %+v", f)
		}
	})

	t.Run("index advisor", func(t *testing.T) {
		a, err := indexadvisor.New(fmt.Sprintf("postgres://pgsm_index_advisor:pgsm_index_advisor@%s/other", addr), 5*time.Second, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		o := opts
		o.Indexes = a
		f := Run(ctx, super, o)
		if last := f[len(f)-1]; last.Level != Warn || !strings.Contains(last.Message, "the index advisor") {
			t.Errorf("last finding = %+v, want a warning about the index advisor: no hypopg in this database, or PostgreSQL is too old", last)
		}
	})
}

// TestRunNotPreloaded: the extension exists, but the server was started
// without the library.
func TestRunNotPreloaded(t *testing.T) {
	addr := testpg.Start(t, "shared_preload_libraries=")
	f := Run(context.Background(), testpg.Pool(t, addr, "pgsm_exporter", "postgres"), Options{Timeout: 5 * time.Second, RefreshInterval: time.Minute})
	if last := f[len(f)-1]; last.Level != Fail || !strings.Contains(last.Fix, "shared_preload_libraries") {
		t.Errorf("findings = %+v, want a failure about shared_preload_libraries", f)
	}
}
