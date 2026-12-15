// Package module runs optional collectors next to the pg_stat_monitor
// core. Each module reads one more statistics source (pg_stat_activity,
// pg_locks, an extension), is switched on with --collector.<name>, and
// checks on every scrape whether it can run against the connected
// database, so a missing extension turns a module off instead of
// failing the scrape.
package module

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// Module is one optional collector.
type Module interface {
	// Detect reports whether the module can run against the connected
	// database (extension installed, PostgreSQL version, privileges), and
	// if not, why.
	Detect(ctx context.Context) (ok bool, reason string, err error)
	Describe(ch chan<- *prometheus.Desc)
	// Collect sends the module's metrics. On error it may have sent some.
	Collect(ctx context.Context, ch chan<- prometheus.Metric) error
}

// Deps is what a module may use.
type Deps struct {
	Pool   *pgxpool.Pool
	Logger *slog.Logger
}

// Entry describes a module in the registry.
type Entry struct {
	Name        string // flag --collector.<Name>; also the "module" label
	Description string
	Default     bool
	// Flags registers the module's own options (optional). They are
	// named --collector.<Name>.<option>.
	Flags func(fs *flag.FlagSet)
	New   func(Deps) Module
}

var registry []Entry

// Register adds a module; modules call it from init.
func Register(e Entry) {
	registry = append(registry, e)
	slices.SortFunc(registry, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
}

// Selection holds the --collector.<name> flags.
type Selection struct {
	enabled map[string]*bool
}

// RegisterFlags adds --collector.<name> for every module, and each
// module's own options, to fs.
func RegisterFlags(fs *flag.FlagSet) *Selection {
	s := &Selection{enabled: map[string]*bool{}}
	for _, e := range registry {
		s.enabled[e.Name] = fs.Bool("collector."+e.Name, e.Default,
			"Enable the "+e.Name+" module: "+e.Description)
		if e.Flags != nil {
			e.Flags(fs)
		}
	}
	return s
}

// running is one module the Collector runs, with its last availability.
type running struct {
	name      string
	enabled   bool
	module    Module // nil when disabled
	available bool
	reason    string
}

// Collector runs the enabled modules on every scrape, one after
// another, each with its own timeout, and reports on each module.
type Collector struct {
	mods    []*running
	timeout time.Duration
	logger  *slog.Logger

	mu       sync.Mutex // serializes scrapes, guarding available/reason
	errors   *prometheus.CounterVec
	enabled  *prometheus.Desc
	avail    *prometheus.Desc
	duration *prometheus.Desc
}

// NewCollector builds the enabled modules from the registry. timeout
// bounds each module's work per scrape.
func NewCollector(sel *Selection, deps Deps, timeout time.Duration) *Collector {
	enabled := map[string]bool{}
	for name, on := range sel.enabled {
		enabled[name] = *on
	}
	return newCollector(registry, enabled, deps, timeout)
}

func newCollector(entries []Entry, enabled map[string]bool, deps Deps, timeout time.Duration) *Collector {
	c := &Collector{
		timeout: timeout,
		logger:  deps.Logger,
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pgsm_exporter_module_scrape_errors_total",
			Help: "Failed module scrapes, by module.",
		}, []string{"module"}),
		enabled: prometheus.NewDesc("pgsm_exporter_module_enabled",
			"Whether the module is switched on with --collector.<module> (1) or not (0).", []string{"module"}, nil),
		avail: prometheus.NewDesc("pgsm_exporter_module_available",
			"Whether an enabled module can run against the connected database; see the exporter log for why not.", []string{"module"}, nil),
		duration: prometheus.NewDesc("pgsm_exporter_module_scrape_duration_seconds",
			"How long the module's last scrape took.", []string{"module"}, nil),
	}
	for _, e := range entries {
		r := &running{name: e.Name, enabled: enabled[e.Name]}
		if r.enabled {
			r.module = e.New(deps)
			c.errors.WithLabelValues(e.Name) // pre-create at 0
		}
		c.mods = append(c.mods, r)
	}
	return c
}

// Describe sends the descriptors of the framework and the enabled modules.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.enabled
	ch <- c.avail
	ch <- c.duration
	c.errors.Describe(ch)
	for _, r := range c.mods {
		if r.module != nil {
			r.module.Describe(ch)
		}
	}
}

// Collect runs on every scrape.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.mods {
		ch <- prometheus.MustNewConstMetric(c.enabled, prometheus.GaugeValue, b2f(r.enabled), r.name)
		if r.module != nil {
			c.collect(r, ch)
		}
	}
	c.errors.Collect(ch)
}

func (c *Collector) collect(r *running, ch chan<- prometheus.Metric) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	defer func() {
		ch <- prometheus.MustNewConstMetric(c.duration, prometheus.GaugeValue, time.Since(start).Seconds(), r.name)
	}()

	ok, reason, err := r.module.Detect(ctx)
	if err != nil {
		c.logger.Error("module detection failed", "module", r.name, "err", err)
		c.errors.WithLabelValues(r.name).Inc()
		return // availability unknown: send nothing rather than a guess
	}
	// Log only when availability changes, not on every scrape.
	if ok != r.available || reason != r.reason {
		if ok {
			c.logger.Info("module available", "module", r.name)
		} else {
			c.logger.Warn("module unavailable", "module", r.name, "reason", reason)
		}
		r.available, r.reason = ok, reason
	}
	ch <- prometheus.MustNewConstMetric(c.avail, prometheus.GaugeValue, b2f(ok), r.name)
	if !ok {
		return
	}
	if err := r.module.Collect(ctx, ch); err != nil {
		c.logger.Error("module scrape failed", "module", r.name, "err", err)
		c.errors.WithLabelValues(r.name).Inc()
	}
}

// Status says whether an enabled module can run.
type Status struct {
	Name      string
	Available bool
	Reason    string // why not
	Err       error  // the question could not be answered
}

// Check asks every enabled module whether it can run against the
// connected database, without collecting anything.
func (c *Collector) Check(ctx context.Context) []Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	var all []Status
	for _, r := range c.mods {
		if r.module == nil {
			continue
		}
		st := Status{Name: r.name}
		mctx, cancel := context.WithTimeout(ctx, c.timeout)
		st.Available, st.Reason, st.Err = r.module.Detect(mctx)
		cancel()
		all = append(all, st)
	}
	return all
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// Err returns the first configuration error of an enabled module (one
// implementing InitErr), so the exporter can refuse to start with it
// rather than run without the module.
func (c *Collector) Err() error {
	for _, r := range c.mods {
		if m, ok := r.module.(interface{ InitErr() error }); ok && m.InitErr() != nil {
			return fmt.Errorf("module %s: %w", r.name, m.InitErr())
		}
	}
	return nil
}
