// Package stability_test checks the exporter's metrics against
// metrics.lock, the list of every metric name, its labels and its
// stability level. See docs/stability.md.
package stability_test

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	versioncollector "github.com/prometheus/client_golang/prometheus/collectors/version"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/module"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/store"
)

const lockPath = "../../metrics.lock"

var update = flag.Bool("update", false, "rewrite metrics.lock from the current metrics, keeping existing levels; new metrics get alpha")

// levels are the stability levels, in the order docs/stability.md lists them.
var levels = []string{"stable", "beta", "alpha", "deprecated"}

// groupByLabel stands for the --pgsm.group-by labels, which the user chooses.
const groupByLabel = "group_by"

type entry struct {
	name   string
	level  string
	labels string // comma-separated, as declared
}

// descPattern reads a Desc's String(): its name and variable labels.
var descPattern = regexp.MustCompile(`fqName: "([^"]+)".*variableLabels: \{([^}]*)\}`)

// current returns every metric the exporter can expose with all modules
// on, except go_*, process_* and the user's own custom metrics.
func current(t *testing.T) map[string]entry {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	sel := module.RegisterFlags(fs)
	var args []string
	fs.VisitAll(func(f *flag.Flag) {
		// Every module but custom, whose metrics come from the user's file;
		// its self-metrics are added below.
		if strings.HasPrefix(f.Name, "collector.") && strings.Count(f.Name, ".") == 1 && f.Name != "collector.custom" {
			args = append(args, "--"+f.Name+"=true")
		}
	})
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}

	core := collector.New(nil, collector.Config{
		GroupBy: []collector.GroupField{{Label: groupByLabel, CommentKey: groupByLabel}},
	}, logger)
	collectors := []prometheus.Collector{
		core,
		module.NewCollector(sel, module.Deps{Logger: logger}, time.Second),
		describer{module.NewCustom(&module.CustomConfig{}, nil)},
		versioncollector.NewCollector("pgsm_exporter"),
		store.New(nil, store.Config{}, logger),
	}

	got := map[string]entry{}
	for _, c := range collectors {
		ch := make(chan *prometheus.Desc)
		go func() { c.Describe(ch); close(ch) }()
		for d := range ch {
			m := descPattern.FindStringSubmatch(d.String())
			if m == nil {
				t.Fatalf("cannot parse %s", d)
			}
			got[m[1]] = entry{name: m[1], labels: strings.ReplaceAll(m[2], " ", "")}
		}
	}
	return got
}

// describer adapts a module to prometheus.Collector for Describe only.
type describer struct {
	m interface{ Describe(chan<- *prometheus.Desc) }
}

func (d describer) Describe(ch chan<- *prometheus.Desc) { d.m.Describe(ch) }
func (d describer) Collect(chan<- prometheus.Metric)    {}

func readLock(t *testing.T) map[string]entry {
	t.Helper()
	f, err := os.Open(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	out := map[string]entry{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields) > 3 {
			t.Fatalf("metrics.lock:%d: want \"name level [labels]\", got %q", n, line)
		}
		e := entry{name: fields[0], level: fields[1]}
		if len(fields) == 3 {
			e.labels = fields[2]
		}
		if !slices.Contains(levels, e.level) {
			t.Fatalf("metrics.lock:%d: level %q is not one of %v", n, e.level, levels)
		}
		out[e.name] = e
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMetricsLock(t *testing.T) {
	got := current(t)
	lock := readLock(t)

	if *update {
		writeLock(t, got, lock)
		return
	}

	var problems []string
	for _, name := range sortedKeys(got) {
		l, ok := lock[name]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s is new: add it to metrics.lock with a level (usually alpha)", name))
		case l.labels != got[name].labels:
			problems = append(problems, fmt.Sprintf("%s (%s) labels changed from %q to %q", name, l.level, l.labels, got[name].labels))
		}
	}
	for _, name := range sortedKeys(lock) {
		if _, ok := got[name]; !ok {
			problems = append(problems, fmt.Sprintf("%s (%s) is in metrics.lock but no longer exported", name, lock[name].level))
		}
	}
	if len(problems) > 0 {
		t.Errorf("metrics differ from metrics.lock. A change to a stable or beta metric needs the deprecation process in docs/stability.md; "+
			"otherwise run `go test ./internal/stability -update` and review the diff.\n  %s", strings.Join(problems, "\n  "))
	}
}

func writeLock(t *testing.T, got, old map[string]entry) {
	t.Helper()
	var b strings.Builder
	b.WriteString(`# Every metric pgsm_exporter can expose, with its labels and stability level.
# Levels and the deprecation process: docs/stability.md.
# "group_by" stands for the labels chosen with --pgsm.group-by.
# Regenerate with: go test ./internal/stability -update (keeps levels; new metrics get alpha).
#
# name level labels
`)
	for _, name := range sortedKeys(got) {
		level := "alpha"
		if o, ok := old[name]; ok {
			level = o.level
		}
		fmt.Fprintf(&b, "%s %s %s\n", name, level, got[name].labels)
	}
	if err := os.WriteFile(lockPath, []byte(strings.ReplaceAll(b.String(), " \n", "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sortedKeys(m map[string]entry) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
