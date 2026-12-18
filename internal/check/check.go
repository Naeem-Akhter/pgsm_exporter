// Package check diagnoses a server's setup for --check: it looks for
// everything the exporter needs, in the order a user sets it up, and says
// how to fix what is missing. It only reads.
package check

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/indexadvisor"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/module"
)

// Level says how much a finding matters.
type Level string

// The levels, from best to worst.
const (
	OK   Level = "ok"
	Info Level = "info" // works; an optional feature is off
	Warn Level = "WARN" // works, but data is missing or will be lost
	Fail Level = "FAIL" // the exporter would not export query data
)

// Finding is the result of one check.
type Finding struct {
	Level   Level
	Message string
	Fix     string // what to do; "" when there is nothing to do
}

// Options is the exporter's configuration, as far as it depends on the
// server's.
type Options struct {
	Timeout         time.Duration // for each step
	RefreshInterval time.Duration
	// Groups are the --pgsm.group-by and --pgsm.compare-by keys.
	Groups  []collector.GroupField
	Modules *module.Collector     // nil without modules
	Indexes *indexadvisor.Advisor // nil when off
}

// Failed reports whether any finding is a Fail.
func Failed(findings []Finding) bool {
	return slices.ContainsFunc(findings, func(f Finding) bool { return f.Level == Fail })
}

// Print writes the findings of one target; name is "" for --pg.dsn.
func Print(w io.Writer, name string, findings []Finding) error {
	var b strings.Builder
	if name != "" {
		fmt.Fprintf(&b, "target %s\n", name)
	}
	for _, f := range findings {
		fmt.Fprintf(&b, "%-4s  %s\n", f.Level, f.Message)
		if f.Fix != "" {
			label := "Fix: "
			if f.Level == Info {
				label = "Option: " // nothing is broken
			}
			indent := "\n      " + strings.Repeat(" ", len(label))
			fmt.Fprintf(&b, "      %s%s\n", label, strings.ReplaceAll(f.Fix, "\n", indent))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// minServer is the oldest PostgreSQL version tested in CI.
const minServer = 140000

// Run checks one server. It stops at the first problem that would make
// the later checks fail too.
func Run(ctx context.Context, pool *pgxpool.Pool, opts Options) []Finding {
	c := &checker{pool: pool, opts: opts}
	if c.server(ctx) && c.extension(ctx) && c.settings(ctx) {
		c.role(ctx)
		c.data(ctx)
	}
	if c.connected {
		c.modules(ctx)
	}
	c.indexAdvisor(ctx)
	return c.findings
}

type checker struct {
	pool      *pgxpool.Pool
	opts      Options
	findings  []Finding
	connected bool
	user, db  string
}

func (c *checker) add(l Level, msg, fix string) {
	c.findings = append(c.findings, Finding{l, msg, fix})
}

// failed records an unexpected database error.
func (c *checker) failed(what string, err error) {
	c.add(Fail, what+": "+err.Error(), "")
}

// row runs a query that returns one row, within the timeout.
func (c *checker) row(ctx context.Context, sql string, dest ...any) error {
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	return c.pool.QueryRow(ctx, sql).Scan(dest...)
}

// server connects and checks the PostgreSQL version.
func (c *checker) server(ctx context.Context) bool {
	var version string
	var num int
	err := c.row(ctx, `SELECT current_setting('server_version'), current_setting('server_version_num')::int,
		current_user::text, current_database()::text`, &version, &num, &c.user, &c.db)
	if err != nil {
		c.add(Fail, "cannot connect to PostgreSQL: "+err.Error(), connectFix(err))
		return false
	}
	c.connected = true
	c.add(OK, fmt.Sprintf("connected to PostgreSQL %s, database %s, as %s", version, c.db, c.user), "")
	if num < minServer {
		c.add(Warn, "PostgreSQL versions before 14 are not tested with the exporter", "")
	}
	return true
}

func connectFix(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "28P01":
			return "correct the user or password in the DSN"
		case "28000":
			return "create the role if it does not exist, and allow this host in pg_hba.conf"
		case "3D000":
			return "correct the database name in the DSN"
		case "53300":
			return "raise max_connections, or close unused connections"
		}
		return ""
	}
	var dns *net.DNSError
	var op *net.OpError
	switch {
	case errors.As(err, &dns):
		return "correct the host name in the DSN"
	case errors.Is(err, context.DeadlineExceeded):
		return "check the host and port in the DSN, and any firewall between here and the server"
	case errors.As(err, &op):
		return "check the host and port in the DSN, that PostgreSQL runs, and that listen_addresses includes this address"
	}
	return ""
}

// extension checks that pg_stat_monitor is preloaded, created and visible.
func (c *checker) extension(ctx context.Context) bool {
	var preloaded, visible bool
	var schema *string
	// The settings only appear in pg_settings once the library is loaded.
	// shared_preload_libraries itself is hidden from ordinary roles.
	err := c.row(ctx, `
SELECT EXISTS (SELECT FROM pg_catalog.pg_settings WHERE name = 'pg_stat_monitor.pgsm_bucket_time'),
       to_regclass('pg_stat_monitor') IS NOT NULL,
       (SELECT n.nspname::text FROM pg_catalog.pg_extension e
        JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
        WHERE e.extname = 'pg_stat_monitor')`, &preloaded, &visible, &schema)
	if err != nil {
		c.failed("cannot look for pg_stat_monitor", err)
		return false
	}
	if !preloaded {
		c.add(Fail, "pg_stat_monitor is not loaded",
			"install the pg_stat_monitor package, add pg_stat_monitor to shared_preload_libraries in postgresql.conf, and restart PostgreSQL")
	}
	if schema == nil {
		c.add(Fail, "the pg_stat_monitor extension is not created in database "+c.db,
			fmt.Sprintf("run in database %s as a superuser: CREATE EXTENSION pg_stat_monitor;\nor name the database that has it in the DSN", c.db))
	} else if !visible {
		c.add(Fail, fmt.Sprintf("role %s cannot find the pg_stat_monitor view, which is in schema %s", c.user, *schema),
			fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s;\nALTER ROLE %[2]s SET search_path = %[1]s, public;", quote(*schema), quote(c.user)))
	}
	if !preloaded || schema == nil || !visible {
		return false
	}
	var version string
	if err := c.row(ctx, `SELECT pg_stat_monitor_version()`, &version); err != nil {
		c.failed("cannot read the pg_stat_monitor version", err)
		return false
	}
	if !supported(version) {
		c.add(Fail, "pg_stat_monitor "+version+" is too old", "upgrade to pg_stat_monitor 2.2.0 or later; 2.4.1 is recommended")
		return false
	}
	c.add(OK, "pg_stat_monitor "+version+" is loaded and created", "")
	return true
}

// supported reports whether version is 2.2 or later. An unknown format
// gets the benefit of the doubt.
func supported(version string) bool {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return true
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return true
	}
	return major > 2 || major == 2 && minor >= 2
}

// settings checks pg_stat_monitor's configuration against the exporter's.
func (c *checker) settings(ctx context.Context) bool {
	var track string
	var bucketSeconds, maxBuckets int
	var plans, comments, apps, normalized bool
	err := c.row(ctx, `
SELECT current_setting('pg_stat_monitor.pgsm_track'),
       (SELECT setting::int FROM pg_catalog.pg_settings WHERE name = 'pg_stat_monitor.pgsm_bucket_time'),
       current_setting('pg_stat_monitor.pgsm_max_buckets')::int,
       current_setting('pg_stat_monitor.pgsm_enable_query_plan')::bool,
       current_setting('pg_stat_monitor.pgsm_extract_comments')::bool,
       coalesce(current_setting('pg_stat_monitor.pgsm_track_application_names', true)::bool, true),
       current_setting('pg_stat_monitor.pgsm_normalized_query')::bool`,
		&track, &bucketSeconds, &maxBuckets, &plans, &comments, &apps, &normalized)
	if err != nil {
		c.failed("cannot read pg_stat_monitor's settings", err)
		return false
	}
	if track == "none" {
		c.add(Fail, "pg_stat_monitor records nothing: pg_stat_monitor.pgsm_track is none", setFix("pgsm_track", "top"))
	}

	bucket := time.Duration(bucketSeconds) * time.Second
	kept := bucket * time.Duration(maxBuckets)
	history := fmt.Sprintf("%d buckets of %s, so %s of history", maxBuckets, bucket, kept)
	switch refresh := c.opts.RefreshInterval; {
	case refresh == 0:
		c.add(Info, history+"; Prometheus must scrape more often than that, because --pgsm.refresh-interval is 0", "")
	case kept < 2*refresh:
		c.add(Warn, fmt.Sprintf("%s: too short for reading every %s", history, refresh),
			fmt.Sprintf("lower --pgsm.refresh-interval to %s or less, or raise pg_stat_monitor.pgsm_max_buckets (needs a restart)", kept/2))
	default:
		c.add(OK, history+", read every "+refresh.String(), "")
	}

	for _, g := range c.opts.Groups {
		switch {
		case g.CommentKey != "" && !comments:
			c.add(Warn, "grouping by comment."+g.CommentKey+" finds nothing: pg_stat_monitor.pgsm_extract_comments is off", setFix("pgsm_extract_comments", "on"))
		case g.CommentKey == "" && !apps:
			c.add(Warn, "grouping by "+g.Label+" finds nothing: pg_stat_monitor.pgsm_track_application_names is off", setFix("pgsm_track_application_names", "on"))
		}
	}
	if !plans {
		c.add(Info, "plans are not captured, so there are no plan changes or sequential scan advice",
			setFix("pgsm_enable_query_plan", "on")+"\nread the plan capture notes in the documentation first")
	}
	if !normalized {
		c.add(Info, "query texts can contain literal values (pg_stat_monitor.pgsm_normalized_query is off), and the query API shows them", "")
	}
	return true
}

func setFix(name, value string) string {
	return fmt.Sprintf("ALTER SYSTEM SET pg_stat_monitor.%s = '%s'; SELECT pg_reload_conf();", name, value)
}

// role checks what the exporter's role may see.
func (c *checker) role(ctx context.Context) {
	var superuser, allStats bool
	err := c.row(ctx, `
SELECT (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user),
       pg_has_role(current_user, 'pg_read_all_stats', 'USAGE')`, &superuser, &allStats)
	switch {
	case err != nil:
		c.failed("cannot read the role's privileges", err)
	case superuser:
		c.add(Warn, "role "+c.user+" is a superuser, which the exporter does not need",
			"CREATE ROLE pgsm_exporter LOGIN PASSWORD '...';\nGRANT pg_read_all_stats TO pgsm_exporter;\nand use that role in the DSN")
	case !allStats:
		c.add(Fail, "role "+c.user+" sees only its own queries", fmt.Sprintf("GRANT pg_read_all_stats TO %s;", quote(c.user)))
	default:
		c.add(OK, "role "+c.user+" can see every user's queries", "")
	}
}

// data checks that the view can be read and has something in it.
func (c *checker) data(ctx context.Context) {
	var queries, done int64
	err := c.row(ctx, `SELECT count(DISTINCT queryid), count(*) FILTER (WHERE bucket_done) FROM pg_stat_monitor`, &queries, &done)
	var pg *pgconn.PgError
	switch {
	case errors.As(err, &pg) && pg.Code == "42501": // insufficient_privilege
		c.add(Fail, "role "+c.user+" may not read pg_stat_monitor: "+pg.Message, fmt.Sprintf("GRANT SELECT ON pg_stat_monitor TO %s;", quote(c.user)))
	case err != nil:
		c.failed("cannot read pg_stat_monitor", err)
	case done == 0:
		c.add(Info, "pg_stat_monitor has no completed bucket yet; metrics appear after the first one that has queries", "")
	default:
		c.add(OK, fmt.Sprintf("pg_stat_monitor has %d different queries now", queries), "")
	}
}

func (c *checker) modules(ctx context.Context) {
	if c.opts.Modules == nil {
		return
	}
	for _, m := range c.opts.Modules.Check(ctx) {
		switch {
		case m.Err != nil:
			c.add(Warn, "module "+m.Name+" cannot run: "+m.Err.Error(), "")
		case !m.Available:
			c.add(Warn, "module "+m.Name+" is unavailable: "+m.Reason, "")
		default:
			c.add(OK, "module "+m.Name+" can run", "")
		}
	}
}

func (c *checker) indexAdvisor(ctx context.Context) {
	if c.opts.Indexes == nil {
		return
	}
	if err := c.opts.Indexes.Check(ctx); err != nil {
		c.add(Warn, "the index advisor is unavailable: "+err.Error(), "")
		return
	}
	c.add(OK, "the index advisor can connect and has hypopg", "")
}

func quote(ident string) string { return pgx.Identifier{ident}.Sanitize() }
