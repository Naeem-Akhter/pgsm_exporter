package check

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/store"
)

// storeSQL reads what decides whether the exporter can write history:
// the tables if they exist, otherwise the right to create them.
const storeSQL = `
WITH s AS (SELECT oid FROM pg_namespace WHERE nspname = 'pgsm'),
     -- Not to_regclass(), which fails without USAGE on the schema.
     t AS (SELECT c.oid FROM pg_class c JOIN s ON c.relnamespace = s.oid WHERE c.relname = 'query_buckets')
SELECT current_setting('server_version'), current_database()::text, current_user::text,
       EXISTS (SELECT 1 FROM s),
       EXISTS (SELECT 1 FROM t),
       has_database_privilege(current_database(), 'CREATE'),
       coalesce((SELECT has_schema_privilege(oid, 'USAGE') AND has_schema_privilege(oid, 'CREATE') FROM s), false),
       coalesce((SELECT has_schema_privilege(s.oid, 'USAGE') AND has_table_privilege(t.oid, 'INSERT') FROM s, t), false),
       coalesce((SELECT extversion FROM pg_extension WHERE extname = 'timescaledb'), ''),
       EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'timescaledb'),
       pg_is_in_recovery()`

// Store checks the database for --store.postgres-dsn. Its problems are
// warnings: without the store the exporter still exports everything.
func Store(ctx context.Context, dsn string, timeout time.Duration) []Finding {
	var out []Finding
	add := func(l Level, msg, fix string) { out = append(out, Finding{l, msg, fix}) }

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		add(Warn, "cannot connect to the history store: "+err.Error(), connectFix(err))
		return out
	}
	defer func() { _ = conn.Close(context.Background()) }()

	var version, db, user, timescale string
	var schema, tables, createSchema, createTables, insert, available, standby bool
	if err := conn.QueryRow(ctx, storeSQL).Scan(&version, &db, &user, &schema, &tables, &createSchema,
		&createTables, &insert, &timescale, &available, &standby); err != nil {
		add(Warn, "cannot check the history store: "+err.Error(), "")
		return out
	}
	add(OK, fmt.Sprintf("connected to PostgreSQL %s, database %s, as %s", version, db, user), "")
	switch {
	case standby:
		add(Warn, "the history store is a standby, which cannot be written to", "Point --store.postgres-dsn at the primary")
	case tables && insert:
		add(OK, "the history tables exist and can be written to", "")
	case tables:
		add(Warn, fmt.Sprintf("role %s cannot write to the history tables", user),
			"They belong to another role; connect as the role that created them")
	case schema && !createTables:
		add(Warn, fmt.Sprintf("role %s cannot create the history tables in the schema pgsm", user),
			fmt.Sprintf("ALTER SCHEMA pgsm OWNER TO %s;", quote(user)))
	case !schema && !createSchema:
		add(Warn, fmt.Sprintf("role %s cannot create the schema pgsm for the history", user),
			fmt.Sprintf("CREATE SCHEMA pgsm AUTHORIZATION %s;", quote(user)))
	default:
		add(OK, "the exporter will create the history tables when it starts", "")
	}
	switch {
	case timescale != "":
		add(OK, "TimescaleDB "+timescale+" is installed", "")
	case available && !tables:
		add(Info, "TimescaleDB is available but not installed in this database; history goes to a plain table",
			"CREATE EXTENSION timescaledb;   -- before the exporter creates its tables")
	}
	return out
}

// ClickHouseStore checks the database for --store.clickhouse-url, with
// warnings as Store.
func ClickHouseStore(ctx context.Context, rawURL string, timeout time.Duration) []Finding {
	var out []Finding
	add := func(l Level, msg, fix string) { out = append(out, Finding{l, msg, fix}) }

	ch, err := store.NewClickHouse(rawURL)
	if err != nil {
		add(Warn, "invalid --store.clickhouse-url: "+err.Error(), "")
		return out
	}
	defer ch.Close()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	version, user, err := ch.Server(ctx)
	if err != nil {
		fix := "Check the host and that the port is ClickHouse's HTTP port (8123, or 8443 with https)"
		var se *store.ServerError
		if errors.As(err, &se) {
			fix = "Check the user and password in --store.clickhouse-url"
		}
		add(Warn, "cannot connect to the history store: "+err.Error(), fix)
		return out
	}
	add(OK, fmt.Sprintf("connected to ClickHouse %s, database %s, as %s", version, ch.Database(), user), "")

	tables, err := ch.Tables(ctx)
	if err != nil {
		add(Warn, "cannot check the history store: "+err.Error(), "")
		return out
	}
	need := []string{"SELECT", "INSERT", "ALTER DELETE"}
	if tables < 2 {
		need = append(need, "CREATE TABLE")
	}
	missing, err := ch.MissingGrants(ctx, need...)
	switch {
	case err != nil:
		add(Warn, "cannot check the privileges on the history store: "+err.Error(), "")
	case len(missing) > 0:
		add(Warn, fmt.Sprintf("user %s lacks %s on the database %s", user, strings.Join(missing, ", "), ch.Database()),
			fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s; GRANT %s ON %[1]s.* TO %[3]s;", ch.Database(), strings.Join(missing, ", "), quote(user)))
	case tables == 2:
		add(OK, "the history tables exist and can be written to", "")
	default:
		add(OK, "the exporter will create the history tables when it starts", "")
	}
	return out
}
