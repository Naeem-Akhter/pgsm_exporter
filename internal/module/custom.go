package module

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"go.yaml.in/yaml/v3"
)

// The custom module runs SQL from a YAML file and exports the result
// rows as metrics, for whatever the built-in collectors do not cover:
// a business table, a replication slot, an extension's view. Each query
// runs in a read-only transaction with its own timeout, can be limited
// to servers that have an extension or a minimum version, and has a cap
// on the series it may produce.

// CustomConfig is the YAML file given with --collector.custom.config.
type CustomConfig struct {
	Queries []CustomQuery `yaml:"queries"`
}

// CustomQuery is one SQL statement and the metrics taken from its rows.
type CustomQuery struct {
	Name              string         `yaml:"name"`               // for logs and the "query" label of self-metrics
	SQL               string         `yaml:"sql"`                // one SELECT; run read-only
	Labels            []string       `yaml:"labels"`             // columns turned into labels, as text
	Metrics           []CustomMetric `yaml:"metrics"`            // numeric columns turned into samples
	RequiresExtension string         `yaml:"requires_extension"` // skip unless this extension is created
	MinServerVersion  int            `yaml:"min_server_version"` // skip below this server_version_num, e.g. 160000
	MaxSeries         int            `yaml:"max_series"`         // rows kept per scrape; default 100
	Timeout           time.Duration  `yaml:"timeout"`            // statement_timeout; default 2s
}

// CustomMetric maps one column to one metric.
type CustomMetric struct {
	Column string `yaml:"column"`
	Name   string `yaml:"name"` // full metric name
	Type   string `yaml:"type"` // gauge (default) or counter
	Help   string `yaml:"help"`
}

var (
	metricNameRE = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	// reservedPrefixes belong to the exporter's own metrics.
	reservedPrefixes = []string{"pgsm_exporter_", "pg_stat_monitor_", "pg_stat_statements_", "pg_wait_sampling_", "pg_stat_activity_", "pg_locks_"}
)

// LoadCustomConfig reads and validates a custom query file. Unknown
// keys are errors, so a typo does not silently drop a setting.
func LoadCustomConfig(path string) (*CustomConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var cfg CustomConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

func (c *CustomConfig) validate() error {
	if len(c.Queries) == 0 {
		return errors.New("no queries")
	}
	queryNames := map[string]bool{}
	metricNames := map[string]bool{}
	for i := range c.Queries {
		q := &c.Queries[i]
		if q.Name == "" || queryNames[q.Name] {
			return fmt.Errorf("query %d: name must be set and unique", i+1)
		}
		queryNames[q.Name] = true
		if strings.TrimSpace(q.SQL) == "" {
			return fmt.Errorf("query %q: sql is empty", q.Name)
		}
		if len(q.Metrics) == 0 {
			return fmt.Errorf("query %q: no metrics", q.Name)
		}
		if q.MaxSeries == 0 {
			q.MaxSeries = 100
		}
		if q.Timeout == 0 {
			q.Timeout = 2 * time.Second
		}
		for _, l := range q.Labels {
			if !labelNameRE.MatchString(l) || strings.HasPrefix(l, "__") {
				return fmt.Errorf("query %q: label %q is not a valid label name", q.Name, l)
			}
		}
		for j := range q.Metrics {
			m := &q.Metrics[j]
			switch {
			case m.Column == "":
				return fmt.Errorf("query %q: metric %d has no column", q.Name, j+1)
			case !metricNameRE.MatchString(m.Name):
				return fmt.Errorf("query %q: %q is not a valid metric name", q.Name, m.Name)
			case metricNames[m.Name]:
				return fmt.Errorf("query %q: metric %q is defined twice", q.Name, m.Name)
			}
			for _, p := range reservedPrefixes {
				if strings.HasPrefix(m.Name, p) {
					return fmt.Errorf("query %q: metric %q uses the exporter's reserved prefix %q", q.Name, m.Name, p)
				}
			}
			if slices.Contains(healthMetricNames, m.Name) {
				return fmt.Errorf("query %q: metric %q is a health module metric", q.Name, m.Name)
			}
			metricNames[m.Name] = true
			if m.Type == "" {
				m.Type = "gauge"
			}
			if m.Type != "gauge" && m.Type != "counter" {
				return fmt.Errorf("query %q: metric %q: type must be gauge or counter", q.Name, m.Name)
			}
			if m.Help == "" {
				m.Help = fmt.Sprintf("Column %s of custom query %s.", m.Column, q.Name)
			}
		}
	}
	return nil
}

var labelNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

var customConfigPath string

func init() {
	Register(Entry{
		Name:        "custom",
		Description: "metrics from your own SQL queries, defined in a YAML file (--collector.custom.config)",
		Flags: func(fs *flag.FlagSet) {
			fs.StringVar(&customConfigPath, "collector.custom.config", "",
				"YAML file with the custom module's queries; see docs/custom-queries.example.yml")
		},
		New: func(d Deps) Module {
			if customConfigPath == "" {
				return &Custom{initErr: errors.New("--collector.custom needs --collector.custom.config")}
			}
			cfg, err := LoadCustomConfig(customConfigPath)
			if err != nil {
				return &Custom{initErr: err}
			}
			return NewCustom(cfg, PGCustom{d.Pool})
		},
	})
}

// CustomRow is one result row: label values and metric values, in the
// order of the query's Labels and Metrics.
type CustomRow struct {
	Labels []string
	Values []float64
}

// CustomSource runs custom queries; tests use a fake.
type CustomSource interface {
	ServerVersion(ctx context.Context) (int, error)
	Extensions(ctx context.Context) (map[string]bool, error)
	Run(ctx context.Context, q CustomQuery) ([]CustomRow, error)
}

// Custom is the custom module.
type Custom struct {
	cfg     *CustomConfig
	src     CustomSource
	initErr error
	descs   map[string]*prometheus.Desc // by metric name

	up      *prometheus.Desc
	errs    *prometheus.CounterVec
	dropped *prometheus.CounterVec
}

// NewCustom returns the module for a validated config.
func NewCustom(cfg *CustomConfig, src CustomSource) *Custom {
	c := &Custom{
		cfg:   cfg,
		src:   src,
		descs: map[string]*prometheus.Desc{},
		up: prometheus.NewDesc("pgsm_exporter_custom_query_up",
			"Whether the custom query ran in the last scrape (1), failed (0); absent when skipped for its requirements.", []string{"query"}, nil),
		errs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pgsm_exporter_custom_query_errors_total", Help: "Failed runs of each custom query.",
		}, []string{"query"}),
		dropped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pgsm_exporter_custom_series_dropped_total", Help: "Rows dropped because a custom query returned more than its max_series, or a duplicate label set.",
		}, []string{"query"}),
	}
	for _, q := range cfg.Queries {
		c.errs.WithLabelValues(q.Name)
		c.dropped.WithLabelValues(q.Name)
		for _, m := range q.Metrics {
			c.descs[m.Name] = prometheus.NewDesc(m.Name, m.Help, q.Labels, nil)
		}
	}
	return c
}

// InitErr reports a configuration error found at startup.
func (c *Custom) InitErr() error { return c.initErr }

// Detect is always true once the config loaded: requirements are per
// query, checked on every scrape.
func (c *Custom) Detect(context.Context) (bool, string, error) {
	if c.initErr != nil {
		return false, c.initErr.Error(), nil
	}
	return true, "", nil
}

// Describe sends every configured metric and the self-metrics.
func (c *Custom) Describe(ch chan<- *prometheus.Desc) {
	if c.initErr != nil {
		return
	}
	for _, d := range c.descs {
		ch <- d
	}
	ch <- c.up
	c.errs.Describe(ch)
	c.dropped.Describe(ch)
}

// Collect runs each query whose requirements the server meets. One
// query's failure is counted and does not stop the others.
func (c *Custom) Collect(ctx context.Context, ch chan<- prometheus.Metric) error {
	defer c.errs.Collect(ch)
	defer c.dropped.Collect(ch)
	version, err := c.src.ServerVersion(ctx)
	if err != nil {
		return err
	}
	exts, err := c.src.Extensions(ctx)
	if err != nil {
		return err
	}
	var failed []string
	for _, q := range c.cfg.Queries {
		if q.MinServerVersion > version || (q.RequiresExtension != "" && !exts[q.RequiresExtension]) {
			continue
		}
		rows, err := c.src.Run(ctx, q)
		if err != nil {
			c.errs.WithLabelValues(q.Name).Inc()
			ch <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 0, q.Name)
			failed = append(failed, fmt.Sprintf("%s: %v", q.Name, err))
			continue
		}
		ch <- prometheus.MustNewConstMetric(c.up, prometheus.GaugeValue, 1, q.Name)
		seen := map[string]bool{}
		kept := 0
		for _, r := range rows {
			key := strings.Join(r.Labels, "\x00")
			if seen[key] || kept >= q.MaxSeries {
				c.dropped.WithLabelValues(q.Name).Inc()
				continue
			}
			seen[key] = true
			kept++
			for i, m := range q.Metrics {
				t := prometheus.GaugeValue
				if m.Type == "counter" {
					t = prometheus.CounterValue
				}
				ch <- prometheus.MustNewConstMetric(c.descs[m.Name], t, r.Values[i], r.Labels...)
			}
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("custom queries failed: %s", strings.Join(failed, "; "))
	}
	return nil
}

// PGCustom implements CustomSource with pgx.
type PGCustom struct{ Pool *pgxpool.Pool }

// ServerVersion returns server_version_num, e.g. 180001.
func (p PGCustom) ServerVersion(ctx context.Context) (int, error) {
	var v int
	err := p.Pool.QueryRow(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&v)
	return v, err
}

// Extensions returns the extensions created in the connected database.
func (p PGCustom) Extensions(ctx context.Context) (map[string]bool, error) {
	rows, err := p.Pool.Query(ctx, `SELECT extname FROM pg_extension`)
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	exts := map[string]bool{}
	for _, n := range names {
		exts[n] = true
	}
	return exts, err
}

// Run executes q in a read-only transaction with q.Timeout as its
// statement_timeout, so a custom query can neither change data nor run
// away. Label columns are read as text; metric columns must be numeric
// or NULL (NULL rows are skipped).
func (p PGCustom) Run(ctx context.Context, q CustomQuery) ([]CustomRow, error) {
	tx, err := p.Pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = "+strconv.FormatInt(q.Timeout.Milliseconds(), 10)); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, q.SQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// pgx reads the result lazily: errors such as a read-only violation or
	// a statement timeout, and the column list, arrive with the first
	// Next.
	more := rows.Next()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	col := map[string]int{}
	for i, f := range rows.FieldDescriptions() {
		col[f.Name] = i
	}
	for _, name := range append(append([]string{}, q.Labels...), metricColumns(q)...) {
		if _, ok := col[name]; !ok {
			return nil, fmt.Errorf("column %q is not in the result", name)
		}
	}

	var out []CustomRow
	for ; more; more = rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		r := CustomRow{Labels: make([]string, len(q.Labels)), Values: make([]float64, len(q.Metrics))}
		for i, l := range q.Labels {
			if v := vals[col[l]]; v != nil {
				r.Labels[i] = fmt.Sprint(v)
			}
		}
		skip := false
		for i, m := range q.Metrics {
			f, ok, err := toFloat(vals[col[m.Column]])
			if err != nil {
				return nil, fmt.Errorf("column %q: %w", m.Column, err)
			}
			if !ok {
				skip = true
				break
			}
			r.Values[i] = f
		}
		if !skip {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

func metricColumns(q CustomQuery) []string {
	cols := make([]string, len(q.Metrics))
	for i, m := range q.Metrics {
		cols[i] = m.Column
	}
	return cols
}

// toFloat converts a numeric column value; ok is false for NULL.
func toFloat(v any) (f float64, ok bool, err error) {
	switch x := v.(type) {
	case nil:
		return 0, false, nil
	case int16:
		return float64(x), true, nil
	case int32:
		return float64(x), true, nil
	case int64:
		return float64(x), true, nil
	case float32:
		return float64(x), true, nil
	case float64:
		return x, true, nil
	case bool:
		if x {
			return 1, true, nil
		}
		return 0, true, nil
	case pgtype.Numeric: // numeric columns, e.g. sum() or pg_wal_lsn_diff()
		if !x.Valid {
			return 0, false, nil
		}
		f8, err := x.Float64Value()
		return f8.Float64, f8.Valid, err
	}
	return 0, false, fmt.Errorf("value of type %T is not numeric", v)
}
