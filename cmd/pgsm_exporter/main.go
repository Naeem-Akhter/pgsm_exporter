// Command pgsm_exporter serves PostgreSQL / pg_stat_monitor metrics
// for Prometheus on /metrics.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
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
	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/mcpserver"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/module"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/otlp"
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
	// --collector.<name> for each optional module, plus its own options.
	modules := module.RegisterFlags(flag.CommandLine)
	showVersion := flag.Bool("version", false, "Print version information and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.Print(program))
		os.Exit(0)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	logger.Info("starting "+program, "version", version.Version, "revision", version.GetRevision())

	if *dsn == "" {
		logger.Error("no DSN given: set --pg.dsn or PGSM_EXPORTER_DSN")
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

	// Fail at startup on a broken web config, instead of on every request.
	if *webConfig != "" {
		if err := web.Validate(*webConfig); err != nil {
			logger.Error("invalid web config file", "file", *webConfig, "err", err)
			os.Exit(1)
		}
	}

	// pgxpool.New only parses the DSN; it connects lazily. So the exporter
	// starts even if PostgreSQL is down, and reports pg_up 0 meanwhile.
	pool, err := pgxpool.New(context.Background(), *dsn)
	if err != nil {
		logger.Error("invalid DSN", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	// Our own registry, rather than the global default one, so we choose
	// exactly which collectors appear on /metrics.
	reg := prometheus.NewRegistry()
	src := collector.PGSource{Pool: pool}
	coll := collector.New(src, collector.Config{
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
	}, logger)
	mods := module.NewCollector(modules, module.Deps{Pool: pool, Logger: logger}, *timeout)
	if err := mods.Err(); err != nil {
		logger.Error("invalid module configuration", "err", err)
		os.Exit(1)
	}
	reg.MustRegister(
		coll,
		mods,
		// pgsm_exporter_build_info{version, revision, goversion, ...} 1
		versioncollector.NewCollector(program),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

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
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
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
	queries := api.NewQueries(src, coll, *timeout, logger)
	queries.SetRegressionThresholds(*regressionMinCalls, *regressionFactor)
	if *queryAPI {
		mux.Handle("/api/v1/", api.New(queries))
		links = append(links,
			web.LandingLinks{Address: "api/v1/queries", Text: "Tracked queries (JSON)"},
			web.LandingLinks{Address: "api/v1/report?format=markdown", Text: "Snapshot report with advisor findings"},
			web.LandingLinks{Address: "api/v1/compare", Text: "Queries slower than a day ago (JSON)"})
	}
	if *mcpOn {
		mux.Handle("/mcp", mcpserver.Handler(mcpserver.New(queries, version.Version)))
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

	// ctx is cancelled when we receive Ctrl-C or SIGTERM (docker stop).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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
