// Command pgsm_exporter serves PostgreSQL / pg_stat_monitor metrics
// for Prometheus on /metrics.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	versioncollector "github.com/prometheus/client_golang/prometheus/collectors/version"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/version"
	"github.com/prometheus/exporter-toolkit/web"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/api"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/check"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/indexadvisor"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/mcpserver"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/module"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/otlp"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/store"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/targets"
)

// program is the name used in --version output and the build_info metric.
const program = "pgsm_exporter"

func main() {
	// version.Version is set at build time with
	//   -ldflags "-X github.com/prometheus/common/version.Version=1.2.3"
	// (goreleaser and the Dockerfile do this). A plain "go build" leaves it
	// empty; the git revision is still filled in from Go's build info.
	if version.Version == "" {
		version.Version = "dev"
	}

	// Flags fall back to environment variables, so the same binary works
	// from a shell, systemd, or a container.
	dsn := flag.String("pg.dsn", os.Getenv("PGSM_EXPORTER_DSN"),
		"PostgreSQL connection string (env PGSM_EXPORTER_DSN)")
	targetsFile := flag.String("config.targets", os.Getenv("PGSM_EXPORTER_TARGETS"),
		"Watch several servers listed in this YAML file instead of --pg.dsn; each one's series get a target label (env PGSM_EXPORTER_TARGETS)")
	refreshInterval := flag.Duration("pgsm.refresh-interval", time.Minute,
		"Also read completed pg_stat_monitor buckets this often between scrapes, so none is lost when scrapes stop for longer than pgsm_max_buckets × pgsm_bucket_time (0 reads only on scrape)")
	listen := flag.String("web.listen-address", envOr("PGSM_EXPORTER_LISTEN", ":9188"),
		"Address to serve /metrics on (env PGSM_EXPORTER_LISTEN)")
	webConfig := flag.String("web.config.file", os.Getenv("PGSM_EXPORTER_WEB_CONFIG"),
		"Path to a web configuration file for TLS and basic auth; see the Prometheus exporter-toolkit docs (env PGSM_EXPORTER_WEB_CONFIG)")
	timeout := flag.Duration("scrape.timeout", 5*time.Second,
		"Maximum time one scrape may spend querying PostgreSQL")
	topN := flag.Int("pgsm.top-n", 50,
		"Export per-query metrics for at most this many queries (caps label cardinality)")
	histTopN := flag.Int("pgsm.histogram-top-n", 20,
		"Export latency histograms for at most this many of the top queries (each adds about 24 series; 0 disables)")
	errTopN := flag.Int("pgsm.errors-top-n", 20,
		"Export per-query error counts for at most this many (query, SQLSTATE) pairs, ranked by failures")
	groupBy := flag.String("pgsm.group-by", os.Getenv("PGSM_EXPORTER_GROUP_BY"),
		"Comma-separated workload dimensions: application_name and/or comment.<key> for sqlcommenter keys, e.g. \"application_name,comment.route\" (env PGSM_EXPORTER_GROUP_BY; empty disables the workload metrics)")
	groupLimit := flag.Int("pgsm.group-by-limit", 100,
		"Export at most this many workload groups; load from later groups is counted under the value __other__")
	halfLife := flag.Duration("pgsm.rank-half-life", 15*time.Minute,
		"Rank queries for the top-N cuts by recent execution time, which counts half as much after each half-life; 0 ranks by total time since tracking started")
	compareRetention := flag.Duration("pgsm.compare-retention", 25*time.Hour,
		"Keep per-query sums per 5-minute slot for this long, for /api/v1/compare and the compare_windows tool (the last hour against the same hour a day earlier needs 25h; 0 disables the comparison)")
	compareBy := flag.String("pgsm.compare-by", os.Getenv("PGSM_EXPORTER_COMPARE_BY"),
		"Also compare queries between values of this key, such as releases: application_name or comment.<key> for an sqlcommenter key, e.g. comment.release (env PGSM_EXPORTER_COMPARE_BY; empty disables). Values are kept in memory, never as labels")
	compareValues := flag.Int("pgsm.compare-values", 5,
		"Keep per-query totals for this many of the most recent --pgsm.compare-by values")
	regressionMinCalls := flag.Int64("advisor.regression-min-calls", 100,
		"Calls a query needs in each window before the snapshot report judges it regressed")
	regressionFactor := flag.Float64("advisor.regression-factor", 2,
		"Latency change, above 1, that the snapshot report counts as a regression (query.regression findings)")
	indexDSN := flag.String("advisor.index-dsn", os.Getenv("PGSM_EXPORTER_INDEX_ADVISOR_DSN"),
		"Turn on the index advisor, which connects with this DSN: its role needs SELECT on the application's tables, and hypopg must be installed (PostgreSQL 16 or later; env PGSM_EXPORTER_INDEX_ADVISOR_DSN; with --config.targets set index_advisor per target instead)")
	idle := flag.Duration("pgsm.idle-timeout", time.Hour,
		"Stop tracking a query after this long without activity (bounds memory)")
	queryAPI := flag.Bool("web.query-api", true,
		"Serve /api/v1/queries (SQL text, plans and users of a queryid), /api/v1/report (snapshot report with advisor findings) and /api/v1/compare (queries that got slower), as JSON. Query text can contain literal values; protect it like the database logs (see --web.config.file)")
	mcpOn := flag.Bool("web.mcp", false,
		"Serve /mcp: a read-only Model Context Protocol server, so an AI assistant can ask for the top queries, plan changes and the SQL behind a queryid. Same data and protection as --web.query-api")
	otlpEndpoint := flag.String("otlp.endpoint", os.Getenv("PGSM_EXPORTER_OTLP_ENDPOINT"),
		"Also push metrics over OTLP/HTTP to this URL, e.g. http://otel-collector:4318/v1/metrics; headers and TLS follow the OTEL_EXPORTER_OTLP_* environment variables (env PGSM_EXPORTER_OTLP_ENDPOINT; empty disables)")
	otlpInterval := flag.Duration("otlp.interval", 30*time.Second,
		"How often to push over OTLP; keep it shorter than pgsm_bucket_time × pgsm_max_buckets")
	storeDSN := flag.String("store.postgres-dsn", os.Getenv("PGSM_EXPORTER_STORE_POSTGRES_DSN"),
		"Also write every query's statistics per bucket to this PostgreSQL database, as history in the schema pgsm; uses TimescaleDB where it is installed (env PGSM_EXPORTER_STORE_POSTGRES_DSN; empty disables)")
	storeClickHouse := flag.String("store.clickhouse-url", os.Getenv("PGSM_EXPORTER_STORE_CLICKHOUSE_URL"),
		"Write that history to ClickHouse instead, over HTTP: http[s]://user:password@host:8123/database (env PGSM_EXPORTER_STORE_CLICKHOUSE_URL; empty disables)")
	storeTarget := flag.String("store.target", os.Getenv("PGSM_EXPORTER_STORE_TARGET"),
		"Name of the --pg.dsn server in the history store, where several exporters may write; with --config.targets the targets' names are used (env PGSM_EXPORTER_STORE_TARGET)")
	storeRetention := flag.Duration("store.retention", 30*24*time.Hour,
		"Delete history older than this from the store; 0 keeps it forever")
	storeText := flag.Bool("store.query-text", false,
		"Also store the SQL text of queries, which can contain literal values")
	// --collector.<name> for each optional module, plus its own options.
	modules := module.RegisterFlags(flag.CommandLine)
	checkOnly := flag.Bool("check", false,
		"Check the connection, pg_stat_monitor, the role's privileges and the settings that the other flags depend on, say how to fix what is missing, and exit: 1 if the exporter would export no query data, else 0")
	showVersion := flag.Bool("version", false, "Print version information and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.Print(program))
		os.Exit(0)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if *checkOnly {
		// The findings go to stdout; keep only errors of the flags.
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	}
	logger.Info("starting "+program, "version", version.Version, "revision", version.GetRevision())

	// The servers to watch: one unnamed target from --pg.dsn, or the
	// named targets of --config.targets.
	var specs []targets.Target
	switch {
	case *dsn != "" && *targetsFile != "":
		logger.Error("give --pg.dsn or --config.targets, not both")
		os.Exit(1)
	case *targetsFile != "" && *indexDSN != "":
		logger.Error("--advisor.index-dsn does not work with --config.targets; set index_advisor for each target in the file")
		os.Exit(1)
	case *targetsFile != "":
		var err error
		if specs, err = targets.Load(*targetsFile); err != nil {
			logger.Error("cannot read targets", "file", *targetsFile, "err", err)
			os.Exit(1)
		}
	case *dsn != "":
		specs = []targets.Target{{DSN: *dsn}}
		if *indexDSN != "" {
			specs[0].IndexAdvisor = &targets.Credentials{DSN: *indexDSN}
		}
	default:
		logger.Error("no DSN given: set --pg.dsn or PGSM_EXPORTER_DSN, or list servers in --config.targets")
		os.Exit(1)
	}
	if *refreshInterval < 0 {
		logger.Error("invalid flag: --pgsm.refresh-interval must be 0 or more")
		os.Exit(1)
	}

	fields, err := collector.ParseGroupBy(*groupBy)
	if err != nil {
		logger.Error("invalid flag", "err", err)
		os.Exit(1)
	}

	var compareField *collector.GroupField
	if *compareBy != "" {
		cf, err := collector.ParseGroupBy(*compareBy)
		if err != nil || len(cf) != 1 {
			logger.Error("invalid flag: --pgsm.compare-by takes one key: application_name or comment.<key>", "value", *compareBy, "err", err)
			os.Exit(1)
		}
		compareField = &cf[0]
	}
	if *compareRetention < 0 || *compareValues < 2 {
		logger.Error("invalid flag: --pgsm.compare-retention must be 0 or more and --pgsm.compare-values at least 2")
		os.Exit(1)
	}
	if *regressionMinCalls < 1 || !(*regressionFactor > 1) || math.IsInf(*regressionFactor, 0) {
		logger.Error("invalid flag: --advisor.regression-min-calls must be at least 1 and --advisor.regression-factor above 1")
		os.Exit(1)
	}

	if *storeDSN != "" || *storeClickHouse != "" {
		switch {
		case *storeDSN != "" && *storeClickHouse != "":
			logger.Error("give --store.postgres-dsn or --store.clickhouse-url, not both")
			os.Exit(1)
		case specs[0].Name != "" && *storeTarget != "":
			logger.Error("--store.target is for --pg.dsn; with --config.targets the store uses the targets' names")
			os.Exit(1)
		case specs[0].Name == "" && !targets.ValidName(*storeTarget):
			logger.Error("the history store needs --store.target, a name for this server in the store: 1-63 letters, digits, '_', '.' or '-'", "value", *storeTarget)
			os.Exit(1)
		case *storeRetention < 0 || (*storeRetention > 0 && *storeRetention < time.Hour):
			logger.Error("invalid flag: --store.retention must be 0 or at least 1h")
			os.Exit(1)
		}
	}

	// Fail at startup on a broken web config, instead of on every request.
	if *webConfig != "" {
		if err := web.Validate(*webConfig); err != nil {
			logger.Error("invalid web config file", "file", *webConfig, "err", err)
			os.Exit(1)
		}
	}

	// ctx is cancelled when we receive Ctrl-C or SIGTERM (docker stop).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := collector.Config{
		TopN:          *topN,
		HistogramTopN: *histTopN,
		ErrorsTopN:    *errTopN,
		IdleTimeout:   *idle,
		RankHalfLife:  *halfLife,
		ScrapeTimeout: *timeout,
		GroupBy:       fields,
		GroupLimit:    *groupLimit,

		CompareRetention: *compareRetention,
		CompareBy:        compareField,
		CompareValues:    *compareValues,
	}
	if *checkOnly {
		groups := slices.Clone(fields)
		if compareField != nil {
			groups = append(groups, *compareField)
		}
		if !runCheck(ctx, os.Stdout, specs, cfg, modules, check.Options{
			Timeout: *timeout, RefreshInterval: *refreshInterval, Groups: groups,
		}, *storeDSN, *storeClickHouse, logger) {
			os.Exit(1)
		}
		return
	}

	var history *historyStore
	if *storeDSN != "" || *storeClickHouse != "" {
		backend, kind, err := openStore(*storeDSN, *storeClickHouse, logger)
		if err != nil {
			logger.Error("invalid history store", "err", err)
			os.Exit(1)
		}
		history = &historyStore{
			writer:    store.New(backend, store.Config{Retention: *storeRetention}, logger),
			name:      *storeTarget,
			kind:      kind,
			queryText: *storeText,
		}
	}

	var watched []*target
	for _, spec := range specs {
		t, err := newTarget(spec, cfg, modules, *timeout, history, logger)
		if err != nil {
			logger.Error("cannot set up target", "target", spec.Name, "err", err)
			os.Exit(1)
		}
		defer t.pool.Close()
		watched = append(watched, t)
		if *refreshInterval > 0 {
			go t.coll.RunRefresh(ctx, *refreshInterval)
		}
	}
	if len(specs) > 1 || specs[0].Name != "" {
		logger.Info("watching targets", "count", len(watched), "file", *targetsFile)
	}

	// /metrics gathers the process-wide metrics once, plus every target's
	// collectors, labelled with its name in multi-target mode. One registry
	// runs all collectors concurrently, so a target that is down costs the
	// scrape one --scrape.timeout, not one per target.
	all := prometheus.NewRegistry()
	all.MustRegister(
		// pgsm_exporter_build_info{version, revision, goversion, ...} 1
		versioncollector.NewCollector(program),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	for _, t := range watched {
		t.register(all)
	}
	if history != nil {
		all.MustRegister(history.writer)
		history.writer.Start()
		logger.Info("writing history", "store", history.kind, "retention", *storeRetention, "query_text", *storeText)
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			history.writer.Close(ctx)
		}()
	}
	var reg prometheus.Gatherer = all

	if *otlpEndpoint != "" {
		stopOTLP, err := otlp.Start(context.Background(), otlp.Config{
			Endpoint: *otlpEndpoint, Interval: *otlpInterval, Version: version.Version,
		}, reg)
		if err != nil {
			logger.Error("cannot set up OTLP push", "endpoint", *otlpEndpoint, "err", err)
			os.Exit(1)
		}
		logger.Info("pushing metrics over OTLP", "endpoint", *otlpEndpoint, "interval", *otlpInterval)
		// Push once more on shutdown, so the last scrape's data is sent.
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := stopOTLP(ctx); err != nil {
				logger.Error("final OTLP push failed", "err", err)
			}
		}()
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", metricsHandler(reg, watched))
	// Liveness of the exporter process only. Whether PostgreSQL is
	// reachable is pg_up's job, so a database outage does not get the
	// exporter restarted.
	mux.HandleFunc("/-/healthy", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("OK\n"))
	})
	links := []web.LandingLinks{
		{Address: "metrics", Text: "Metrics"},
		{Address: "-/healthy", Text: "Health"},
	}
	apis := map[string]http.Handler{}
	var mcpTargets []mcpserver.Target
	for _, t := range watched {
		t.queries.SetRegressionThresholds(*regressionMinCalls, *regressionFactor)
		apis[t.name] = api.New(t.queries)
		mcpTargets = append(mcpTargets, mcpserver.Target{Name: t.name, Queries: t.queries})
	}
	if *queryAPI {
		if h, single := apis[""]; single {
			mux.Handle("/api/v1/", h)
		} else {
			mux.Handle("/api/v1/", api.Targets(apis))
		}
		links = append(links,
			web.LandingLinks{Address: "api/v1/queries", Text: "Tracked queries (JSON)"},
			web.LandingLinks{Address: "api/v1/report?format=markdown", Text: "Snapshot report with advisor findings"},
			web.LandingLinks{Address: "api/v1/compare", Text: "Queries slower than a day ago (JSON)"})
	}
	if *mcpOn {
		mux.Handle("/mcp", mcpserver.Handler(mcpserver.New(mcpTargets, version.Version)))
		logger.Info("serving MCP", "path", "/mcp")
	}
	landing, err := web.NewLandingPage(web.LandingConfig{
		Name:        program,
		Description: "Prometheus exporter for PostgreSQL pg_stat_monitor query statistics",
		Version:     version.Info(),
		Links:       links,
	})
	if err != nil {
		logger.Error("cannot build landing page", "err", err)
		os.Exit(1)
	}
	mux.Handle("/", landing) // also answers 404 for unknown paths
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	// exporter-toolkit adds TLS and basic auth from --web.config.file
	// (plain HTTP when it is empty), and rereads that file on each new
	// connection, so certificates can be rotated without a restart.
	listenAddrs := []string{*listen}
	systemdSocket := false
	webFlags := &web.FlagConfig{
		WebListenAddresses: &listenAddrs,
		WebSystemdSocket:   &systemdSocket,
		WebConfigFile:      webConfig,
	}

	// Serve in a goroutine so main can wait for a shutdown signal.
	go func() {
		// web.ListenAndServe logs the address and whether TLS is on.
		if err := web.ListenAndServe(srv, webFlags, logger); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server failed", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx) // let in-flight scrapes finish
}

// envOr returns the environment variable key, or def if it is unset.
func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

// target is one watched server: its connection pool, collectors and the
// registry its metrics are gathered from.
type target struct {
	name    string // "" for --pg.dsn: no target label
	pool    *pgxpool.Pool
	coll    *collector.Collector
	mods    *module.Collector
	indexes *indexadvisor.Advisor // nil when off
	reg     *prometheus.Registry  // this target only, for /metrics?target=
	queries *api.Queries
	// collectors are registered in reg and in the combined registry.
	collectors []prometheus.Collector
}

// register adds the target's collectors to r, with the target label in
// multi-target mode.
func (t *target) register(r prometheus.Registerer) {
	if t.name != "" {
		r = prometheus.WrapRegistererWith(prometheus.Labels{"target": t.name}, r)
	}
	r.MustRegister(t.collectors...)
}

// historyStore is the --store.* configuration; nil when off.
type historyStore struct {
	writer    *store.Writer
	name      string // of the --pg.dsn server
	kind      string // for the log
	queryText bool
}

// openStore returns the backend of whichever setting is not empty.
func openStore(postgresDSN, clickHouseURL string, logger *slog.Logger) (store.Backend, string, error) {
	if clickHouseURL != "" {
		b, err := store.NewClickHouse(clickHouseURL)
		if err != nil {
			return nil, "", fmt.Errorf("--store.clickhouse-url: %w", err)
		}
		return b, "clickhouse", nil
	}
	b, err := store.NewPostgres(postgresDSN, logger)
	if err != nil {
		return nil, "", fmt.Errorf("--store.postgres-dsn: %w", err)
	}
	return b, "postgres", nil
}

// watch makes the collector of cfg write its buckets to the store, and
// returns the function that tells the store which collector that is.
func (h *historyStore) watch(name string, cfg *collector.Config, src collector.PGSource) func(*collector.Collector) {
	st := &store.Target{Name: name, RestoreWindow: cfg.CompareRetention, RestorePerSlot: cfg.QueriesPerSlot()}
	if name == "" {
		st.Name = h.name
	}
	if h.queryText {
		st.Texts = src.QueryTexts
	}
	cfg.OnBuckets = func(stats []collector.QueryStat, bounds []float64) { h.writer.Add(st, stats, bounds) }
	return func(c *collector.Collector) {
		if cfg.CompareRetention > 0 {
			st.Restore = c.Restore
		}
	}
}

func newTarget(spec targets.Target, cfg collector.Config, modules *module.Selection, timeout time.Duration, history *historyStore, logger *slog.Logger) (*target, error) {
	dsn, err := spec.ResolveDSN()
	if err != nil {
		return nil, err
	}
	if spec.Name != "" {
		logger = logger.With("target", spec.Name)
	}
	// pgxpool.New only parses the DSN; it connects lazily. So the exporter
	// starts even if PostgreSQL is down, and reports pg_up 0 meanwhile.
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid DSN: %w", err)
	}
	src := collector.PGSource{Pool: pool}
	setCollector := func(*collector.Collector) {}
	if history != nil {
		setCollector = history.watch(spec.Name, &cfg, src)
	}
	coll := collector.New(src, cfg, logger)
	setCollector(coll)
	mods := module.NewCollector(modules, module.Deps{Pool: pool, Logger: logger}, timeout)
	if err := mods.Err(); err != nil {
		pool.Close()
		return nil, fmt.Errorf("invalid module configuration: %w", err)
	}
	// Our own registries, rather than the global default one, so we
	// choose exactly which collectors appear on /metrics.
	t := &target{
		name:       spec.Name,
		pool:       pool,
		coll:       coll,
		mods:       mods,
		reg:        prometheus.NewRegistry(),
		queries:    api.NewQueries(src, coll, timeout, logger),
		collectors: []prometheus.Collector{coll, mods},
	}
	t.queries.SetTarget(spec.Name)
	indexDSN, err := spec.ResolveIndexAdvisorDSN()
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("index advisor: %w", err)
	}
	if indexDSN != "" {
		a, err := indexadvisor.New(indexDSN, timeout, logger)
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("invalid index advisor DSN: %w", err)
		}
		t.indexes = a
		t.queries.SetIndexAdvisor(a)
	}
	t.register(t.reg)
	return t, nil
}

// runCheck checks every target, prints the findings and reports whether
// the exporter would work with all of them.
func runCheck(ctx context.Context, w io.Writer, specs []targets.Target, cfg collector.Config, modules *module.Selection, opts check.Options, storeDSN, storeClickHouse string, logger *slog.Logger) bool {
	ok := true
	for i, spec := range specs {
		var findings []check.Finding
		t, err := newTarget(spec, cfg, modules, opts.Timeout, nil, logger)
		if err != nil {
			findings = []check.Finding{{Level: check.Fail, Message: err.Error()}}
		} else {
			opts.Modules, opts.Indexes = t.mods, t.indexes
			findings = check.Run(ctx, t.pool, opts)
			t.pool.Close()
		}
		if i > 0 {
			_, _ = fmt.Fprintln(w)
		}
		_ = check.Print(w, spec.Name, findings)
		ok = ok && !check.Failed(findings)
	}
	if storeDSN != "" {
		_, _ = fmt.Fprintln(w, "\nhistory store")
		_ = check.Print(w, "", check.Store(ctx, storeDSN, opts.Timeout))
	}
	if storeClickHouse != "" {
		_, _ = fmt.Fprintln(w, "\nhistory store")
		_ = check.Print(w, "", check.ClickHouseStore(ctx, storeClickHouse, opts.Timeout))
	}
	return ok
}

// metricsHandler serves every target's metrics, or with ?target=<name>
// only that target's, so a Prometheus job per target can scrape them
// separately.
func metricsHandler(all prometheus.Gatherer, watched []*target) http.Handler {
	one := map[string]http.Handler{}
	for _, t := range watched {
		if t.name != "" {
			one[t.name] = promhttp.HandlerFor(t.reg, promhttp.HandlerOpts{})
		}
	}
	whole := promhttp.HandlerFor(all, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("target")
		if name == "" {
			whole.ServeHTTP(w, r)
			return
		}
		h, ok := one[name]
		if !ok {
			http.Error(w, "unknown target "+name, http.StatusNotFound)
			return
		}
		h.ServeHTTP(w, r)
	})
}
