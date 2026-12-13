package targets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	got, err := Parse([]byte(`
targets:
  - name: orders
    dsn_file: /run/secrets/orders
  - name: billing-db.eu
    dsn_env: BILLING_DSN
    index_advisor: {dsn_env: BILLING_ADVISOR_DSN}
  - name: local
    dsn: postgres://localhost/postgres
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Name != "orders" || got[1].DSNEnv != "BILLING_DSN" || got[2].DSN == "" ||
		got[0].IndexAdvisor != nil || got[1].IndexAdvisor == nil || got[1].IndexAdvisor.DSNEnv != "BILLING_ADVISOR_DSN" {
		t.Errorf("got %+v", got)
	}

	for _, tc := range []struct{ yaml, want string }{
		{`targets: []`, "no targets"},
		{"targets:\n  - name: a\n", "exactly one of"},
		{"targets:\n  - name: a\n    dsn: x\n    dsn_env: Y\n", "exactly one of"},
		{"targets:\n  - name: a\n    dsn: x\n    index_advisor: {}\n", "index_advisor needs exactly one of"},
		{"targets:\n  - name: a\n    dsn: x\n  - name: a\n    dsn: y\n", "listed twice"},
		{"targets:\n  - name: 'a b'\n    dsn: x\n", "must be"},
		{"targets:\n  - name: a\n    dns: x\n", "not found"}, // misspelt key
	} {
		_, err := Parse([]byte(tc.yaml))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Parse(%q) error = %v, want it to mention %q", tc.yaml, err, tc.want)
		}
	}
}

func TestResolveDSN(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dsn")
	if err := os.WriteFile(path, []byte("postgres://from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGSM_TEST_DSN", "postgres://from-env")

	for _, tc := range []struct {
		t    Target
		want string
	}{
		{Target{Name: "f", DSNFile: path}, "postgres://from-file"},
		{Target{Name: "e", DSNEnv: "PGSM_TEST_DSN"}, "postgres://from-env"},
		{Target{Name: "i", DSN: "postgres://inline"}, "postgres://inline"},
	} {
		got, err := tc.t.ResolveDSN()
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.t.Name, got, err, tc.want)
		}
	}

	_, err := Target{Name: "x", DSNEnv: "PGSM_TEST_UNSET"}.ResolveDSN()
	if err == nil || !strings.Contains(err.Error(), "PGSM_TEST_UNSET") {
		t.Errorf("unset variable: err = %v", err)
	}
}

// TestExample keeps the documented example file valid.
func TestExample(t *testing.T) {
	ts, err := Load("../../docs/targets.example.yml")
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 3 {
		t.Errorf("got %d targets, want 3", len(ts))
	}
}
