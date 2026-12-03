//go:build integration

package module

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/testpg"
)

// TestCustomIntegration runs the example queries as the least-privilege
// role, and checks that custom SQL cannot write and is cut off by its
// timeout.
func TestCustomIntegration(t *testing.T) {
	ctx := context.Background()
	addr := testpg.Start(t, "shared_preload_libraries=pg_stat_monitor,pg_stat_statements")
	src := PGCustom{testpg.Pool(t, addr, "pgsm_exporter", "postgres")}

	cfg, err := LoadCustomConfig("../../docs/custom-queries.example.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range cfg.Queries {
		rows, err := src.Run(ctx, q)
		if err != nil {
			t.Errorf("example query %s: %v", q.Name, err)
			continue
		}
		if q.Name == "database_size" && len(rows) == 0 {
			t.Errorf("database_size returned no rows")
		}
	}

	write := CustomQuery{Name: "w", SQL: "CREATE TABLE custom_it (id int)", Timeout: time.Second,
		Metrics: []CustomMetric{{Column: "x", Name: "x"}}}
	if _, err := src.Run(ctx, write); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("write in a custom query: err %v, want a read-only transaction error", err)
	}

	slow := CustomQuery{Name: "slow", SQL: "SELECT pg_sleep(2) IS NULL AS v", Timeout: 100 * time.Millisecond,
		Metrics: []CustomMetric{{Column: "v", Name: "v"}}}
	if _, err := src.Run(ctx, slow); err == nil || !strings.Contains(err.Error(), "statement timeout") {
		t.Errorf("slow custom query: err %v, want a statement timeout", err)
	}

	missing := CustomQuery{Name: "m", SQL: "SELECT 1 AS a", Timeout: time.Second,
		Metrics: []CustomMetric{{Column: "b", Name: "b"}}}
	if _, err := src.Run(ctx, missing); err == nil || !strings.Contains(err.Error(), `column "b"`) {
		t.Errorf("missing column: err %v, want it named", err)
	}
}
