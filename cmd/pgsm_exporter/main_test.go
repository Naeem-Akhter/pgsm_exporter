package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// exporter is the built binary; the tests run it as a user would, so
// they cover the flags and the wiring in main.
var exporter string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "pgsm_exporter")
	if err != nil {
		panic(err)
	}
	exporter = filepath.Join(dir, "pgsm_exporter")
	if out, err := exec.Command("go", "build", "-o", exporter, ".").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// command runs the binary without the caller's PGSM_EXPORTER_* settings.
func command(args ...string) *exec.Cmd {
	cmd := exec.Command(exporter, args...)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "PGSM_EXPORTER_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	return cmd
}

// TestCheckCannotConnect: --check explains the failure on stdout, exits
// with 1 and never prints the password. The setups it diagnoses are in
// internal/check.
func TestCheckCannotConnect(t *testing.T) {
	targets := filepath.Join(t.TempDir(), "targets.yml")
	if err := os.WriteFile(targets, []byte("targets:\n"+
		"  - {name: down, dsn: \"postgres://u:s3cret@127.0.0.1:1/db\"}\n"+
		"  - {name: broken, dsn: \"postgres://u:s3cret@127.0.0.1:x/db\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := command("--check", "--config.targets="+targets)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	_ = cmd.Run()
	if code := cmd.ProcessState.ExitCode(); code != 1 {
		t.Errorf("exit status %d, want 1", code)
	}
	for _, want := range []string{"target down\nFAIL  cannot connect", "Fix: check the host and port", "target broken\nFAIL  invalid DSN"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("no %q in\n%s", want, stdout.String())
		}
	}
	if strings.Contains(stdout.String()+stderr.String(), "s3cret") {
		t.Error("the password was printed")
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// start runs the exporter until the test ends and returns its base URL.
func start(t *testing.T, args ...string) string {
	t.Helper()
	addr := freeAddr(t)
	cmd := command(append(args, "--web.listen-address="+addr)...)
	var logs bytes.Buffer
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		if err := cmd.Wait(); err != nil {
			t.Errorf("exit on interrupt: %v\n%s", err, logs.String())
		}
	})
	url := "http://" + addr
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if resp, err := http.Get(url + "/-/healthy"); err == nil {
			_ = resp.Body.Close()
			return url
		}
	}
	t.Fatal("the exporter did not start listening")
	return ""
}

func fetch(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream, */*")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

const listTools = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

// TestMultiTarget runs two targets that refuse connections: everything
// but the data must work, with each target labelled.
func TestMultiTarget(t *testing.T) {
	file := filepath.Join(t.TempDir(), "targets.yml")
	// Port 1 on loopback refuses at once.
	err := os.WriteFile(file, []byte(`targets:
  - {name: orders, dsn: "postgres://x:x@127.0.0.1:1/x"}
  - {name: billing, dsn: "postgres://x:x@127.0.0.1:1/x"}
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	url := start(t, "--config.targets="+file, "--web.mcp", "--scrape.timeout=2s")

	for _, tc := range []struct {
		method, path, body string
		status             int
		want, not          string
	}{
		{"GET", "/metrics", "", 200, `pg_up{target="orders"} 0`, ""},
		{"GET", "/metrics", "", 200, `pg_up{target="billing"} 0`, ""},
		{"GET", "/metrics", "", 200, "pgsm_exporter_build_info{", ""},
		{"GET", "/metrics?target=orders", "", 200, `pg_up{target="orders"} 0`, "billing"},
		{"GET", "/metrics?target=nope", "", 404, "unknown target", ""},
		{"GET", "/api/v1/queries", "", 400, "target is required: one of billing, orders", ""},
		{"GET", "/api/v1/queries?target=orders", "", 200, "[]", ""},
		{"GET", "/api/v1/report?target=orders&format=markdown", "", 200, "# pg_stat_monitor snapshot report: orders", ""},
		{"POST", "/mcp", listTools, 200, `"list_targets"`, ""},
	} {
		status, body := fetch(t, tc.method, url+tc.path, tc.body)
		if status != tc.status || !strings.Contains(body, tc.want) || (tc.not != "" && strings.Contains(body, tc.not)) {
			t.Errorf("%s %s: %d, want %d with %q and not %q\n%.600s", tc.method, tc.path, status, tc.status, tc.want, tc.not, body)
		}
	}
}

// TestSingleTarget: --pg.dsn adds no target label and needs no ?target=.
func TestSingleTarget(t *testing.T) {
	url := start(t, "--pg.dsn=postgres://x:x@127.0.0.1:1/x", "--web.mcp", "--scrape.timeout=2s")
	if _, body := fetch(t, "GET", url+"/metrics", ""); !strings.Contains(body, "\npg_up 0\n") || strings.Contains(body, `target="`) {
		t.Errorf("/metrics:\n%.600s", body)
	}
	if status, body := fetch(t, "GET", url+"/api/v1/queries", ""); status != 200 {
		t.Errorf("/api/v1/queries: %d %s", status, body)
	}
	if _, body := fetch(t, "POST", url+"/mcp", listTools); !strings.Contains(body, `"top_queries"`) || strings.Contains(body, "list_targets") {
		t.Errorf("/mcp: %.600s", body)
	}
}

func TestBadFlags(t *testing.T) {
	const dsn = "--pg.dsn=postgres://x:x@127.0.0.1:1/x"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no server", nil, "no DSN given"},
		{"dsn and targets", []string{dsn, "--config.targets=x.yml"}, "not both"},
		{"index advisor and targets", []string{"--config.targets=x.yml", "--advisor.index-dsn=postgres://x"}, "set index_advisor for each target"},
		{"missing targets file", []string{"--config.targets=/nonexistent.yml"}, "cannot read targets"},
		{"negative refresh", []string{dsn, "--pgsm.refresh-interval=-1s"}, "--pgsm.refresh-interval"},
		{"store without a name", []string{dsn, "--store.postgres-dsn=postgres://x@127.0.0.1:1/x"}, "needs --store.target"},
		{"two stores", []string{dsn, "--store.postgres-dsn=postgres://x@127.0.0.1:1/x", "--store.clickhouse-url=http://127.0.0.1:1", "--store.target=a"}, "not both"},
		{"bad clickhouse URL", []string{dsn, "--store.clickhouse-url=127.0.0.1:8123", "--store.target=a"}, "--store.clickhouse-url"},
		{"store name for one server only", []string{"--config.targets=../../docs/targets.example.yml", "--store.postgres-dsn=postgres://x@127.0.0.1:1/x", "--store.target=a"}, "uses the targets' names"},
		{"store retention", []string{dsn, "--store.postgres-dsn=postgres://x@127.0.0.1:1/x", "--store.target=a", "--store.retention=5m"}, "--store.retention"},
		{"bad compare-by", []string{dsn, "--pgsm.compare-by=nope"}, "--pgsm.compare-by"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := command(tc.args...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Errorf("err %v, output %s, want %q", err, out, tc.want)
			}
		})
	}
}
