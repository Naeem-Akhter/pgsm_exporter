package module

import (
	"context"
	"flag"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// The health module is a small, curated set of server metrics, so a
// small setup can run this one exporter instead of two. It is not a
// replacement for postgres_exporter's catalog: about twenty metrics that
// answer "is the server healthy" (connections, transactions, cache,
// checkpoints, replication, wraparound, vacuum), read with
// pg_read_all_stats. Counters are PostgreSQL's own cumulative statistics;
// a pg_stat_reset() is an ordinary counter reset to Prometheus.

// HealthServer is server-wide state.
type HealthServer struct {
	InRecovery        bool
	StartTime         float64 // Unix seconds
	MaxConnections    int64
	Connections       int64 // client backends
	AutovacuumWorkers int64 // autovacuum workers running now
}

// HealthDatabase is one database's pg_stat_database row, size and
// transaction ID age.
type HealthDatabase struct {
	Datname                                                string
	XactCommit, XactRollback, BlksRead, BlksHit, TempBytes int64
	Deadlocks, Conflicts                                   int64
	SizeBytes                                              int64
	FrozenXIDAge                                           int64
}

// HealthCheckpoints is the checkpointer's counters (pg_stat_checkpointer
// on PostgreSQL 17+, pg_stat_bgwriter before).
type HealthCheckpoints struct {
	Timed, Requested        int64
	WriteMillis, SyncMillis float64
	BuffersWritten          int64
}

// HealthReplica is one standby as the primary sees it.
type HealthReplica struct {
	ApplicationName, State string
	ReplayLagSeconds       float64
	ReplayLagBytes         float64
}

// HealthTable is one table of the connected database.
type HealthTable struct {
	Schema, Table string
	DeadTuples    int64
}

// HealthSnapshot is everything the module reads in one scrape.
type HealthSnapshot struct {
	Server      HealthServer
	Databases   []HealthDatabase
	Checkpoints HealthCheckpoints
	Replicas    []HealthReplica
	// ReplayDelaySeconds is, on a standby, how long ago the last replayed
	// transaction committed on the primary; -1 on a primary.
	ReplayDelaySeconds float64
	DeadTupleTables    []HealthTable
}

// HealthSource is the module's database boundary; tests use a fake.
type HealthSource interface {
	Snapshot(ctx context.Context, tablesTopN int) (HealthSnapshot, error)
}

var healthTablesTopN = 10

func init() {
	Register(Entry{
		Name:        "health",
		Description: "a curated set of server health metrics (connections, transactions, cache, checkpoints, replication, wraparound, vacuum)",
		Flags: func(fs *flag.FlagSet) {
			fs.IntVar(&healthTablesTopN, "collector.health.tables-top-n", healthTablesTopN,
				"Tables of the connected database to export dead tuples for, most first")
		},
		New: func(d Deps) Module { return NewHealth(PGHealth{d.Pool}, healthTablesTopN) },
	})
}

// Health is the health module.
type Health struct {
	src  HealthSource
	topN int
	d    map[string]*prometheus.Desc
}

// NewHealth returns the module.
func NewHealth(src HealthSource, tablesTopN int) *Health {
	db := []string{"datname"}
	rep := []string{"application_name", "state"}
	tbl := []string{"schemaname", "relname"}
	desc := map[string]struct {
		help   string
		labels []string
	}{
		"pg_in_recovery":                       {"1 if the server is a standby replaying WAL.", nil},
		"pg_postmaster_start_time_seconds":     {"When the server started, as a Unix time.", nil},
		"pg_connections":                       {"Client connections, of all states.", nil},
		"pg_connections_max":                   {"max_connections.", nil},
		"pg_autovacuum_workers_running":        {"Autovacuum workers running now.", nil},
		"pg_stat_database_xact_commit_total":   {"Committed transactions.", db},
		"pg_stat_database_xact_rollback_total": {"Rolled back transactions.", db},
		"pg_stat_database_blks_read_total":     {"Blocks read from disk or OS cache.", db},
		"pg_stat_database_blks_hit_total":      {"Blocks found in shared buffers.", db},
		"pg_stat_database_temp_bytes_total":    {"Bytes written to temporary files.", db},
		"pg_stat_database_deadlocks_total":     {"Deadlocks detected.", db},
		"pg_stat_database_conflicts_total":     {"Queries cancelled by recovery conflicts (standbys).", db},
		"pg_database_size_bytes":               {"Disk space used by the database.", db},
		"pg_database_frozen_xid_age":           {"Age of the database's oldest unfrozen transaction ID; wraparound protection starts near autovacuum_freeze_max_age and the server stops at about 2 billion.", db},
		"pg_checkpoints_timed_total":           {"Checkpoints started because checkpoint_timeout passed.", nil},
		"pg_checkpoints_requested_total":       {"Checkpoints requested, mostly because max_wal_size was reached.", nil},
		"pg_checkpoint_write_seconds_total":    {"Time spent writing checkpoint buffers.", nil},
		"pg_checkpoint_sync_seconds_total":     {"Time spent syncing checkpoint files.", nil},
		"pg_checkpoint_buffers_written_total":  {"Buffers written by checkpoints.", nil},
		"pg_replication_replay_lag_seconds":    {"On a primary: how far each standby's replay is behind, in time (replay_lag).", rep},
		"pg_replication_replay_lag_bytes":      {"On a primary: how far each standby's replay is behind, in WAL bytes.", rep},
		"pg_replication_replay_delay_seconds":  {"On a standby: time since the last replayed transaction committed on the primary (grows when the primary is idle).", nil},
		"pg_table_dead_tuples":                 {"Dead tuples, for the tables with the most in the connected database (--collector.health.tables-top-n).", tbl},
	}
	h := &Health{src: src, topN: tablesTopN, d: map[string]*prometheus.Desc{}}
	for name, x := range desc {
		h.d[name] = prometheus.NewDesc(name, x.help, x.labels, nil)
	}
	return h
}

// healthMetricNames lists the module's metric names, which custom
// queries may not reuse.
var healthMetricNames []string

func init() {
	for name := range NewHealth(nil, 0).d {
		healthMetricNames = append(healthMetricNames, name)
	}
}

// Detect is always true: the views the module reads exist on every
// supported version.
func (h *Health) Detect(context.Context) (bool, string, error) { return true, "", nil }

// Describe sends the module's descriptors.
func (h *Health) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range h.d {
		ch <- d
	}
}

// Collect reads one snapshot and sends it.
func (h *Health) Collect(ctx context.Context, ch chan<- prometheus.Metric) error {
	s, err := h.src.Snapshot(ctx, h.topN)
	if err != nil {
		return err
	}
	g := func(name string, v float64, lv ...string) {
		ch <- prometheus.MustNewConstMetric(h.d[name], prometheus.GaugeValue, v, lv...)
	}
	c := func(name string, v float64, lv ...string) {
		ch <- prometheus.MustNewConstMetric(h.d[name], prometheus.CounterValue, v, lv...)
	}
	g("pg_in_recovery", b2f(s.Server.InRecovery))
	g("pg_postmaster_start_time_seconds", s.Server.StartTime)
	g("pg_connections", float64(s.Server.Connections))
	g("pg_connections_max", float64(s.Server.MaxConnections))
	g("pg_autovacuum_workers_running", float64(s.Server.AutovacuumWorkers))
	for _, d := range s.Databases {
		c("pg_stat_database_xact_commit_total", float64(d.XactCommit), d.Datname)
		c("pg_stat_database_xact_rollback_total", float64(d.XactRollback), d.Datname)
		c("pg_stat_database_blks_read_total", float64(d.BlksRead), d.Datname)
		c("pg_stat_database_blks_hit_total", float64(d.BlksHit), d.Datname)
		c("pg_stat_database_temp_bytes_total", float64(d.TempBytes), d.Datname)
		c("pg_stat_database_deadlocks_total", float64(d.Deadlocks), d.Datname)
		c("pg_stat_database_conflicts_total", float64(d.Conflicts), d.Datname)
		g("pg_database_size_bytes", float64(d.SizeBytes), d.Datname)
		g("pg_database_frozen_xid_age", float64(d.FrozenXIDAge), d.Datname)
	}
	cp := s.Checkpoints
	c("pg_checkpoints_timed_total", float64(cp.Timed))
	c("pg_checkpoints_requested_total", float64(cp.Requested))
	c("pg_checkpoint_write_seconds_total", cp.WriteMillis/1000)
	c("pg_checkpoint_sync_seconds_total", cp.SyncMillis/1000)
	c("pg_checkpoint_buffers_written_total", float64(cp.BuffersWritten))
	for _, r := range s.Replicas {
		g("pg_replication_replay_lag_seconds", r.ReplayLagSeconds, r.ApplicationName, r.State)
		g("pg_replication_replay_lag_bytes", r.ReplayLagBytes, r.ApplicationName, r.State)
	}
	if s.ReplayDelaySeconds >= 0 {
		g("pg_replication_replay_delay_seconds", s.ReplayDelaySeconds)
	}
	for _, t := range s.DeadTupleTables {
		g("pg_table_dead_tuples", float64(t.DeadTuples), t.Schema, t.Table)
	}
	return nil
}

// PGHealth implements HealthSource with pgx.
type PGHealth struct{ Pool *pgxpool.Pool }

const healthServerSQL = `
SELECT pg_is_in_recovery(),
       extract(epoch FROM pg_postmaster_start_time())::float8,
       current_setting('max_connections')::bigint,
       count(*) FILTER (WHERE backend_type = 'client backend'),
       count(*) FILTER (WHERE backend_type = 'autovacuum worker'),
       current_setting('server_version_num')::int,
       CASE WHEN pg_is_in_recovery()
            THEN coalesce(extract(epoch FROM clock_timestamp() - pg_last_xact_replay_timestamp()), -1)
            ELSE -1 END::float8
FROM pg_stat_activity`

// pg_database_size needs CONNECT on each database, which PUBLIC has by
// default; databases that refuse connections are skipped.
const healthDatabasesSQL = `
SELECT d.datname, s.xact_commit, s.xact_rollback, s.blks_read, s.blks_hit, s.temp_bytes,
       s.deadlocks, s.conflicts,
       CASE WHEN has_database_privilege(d.datname, 'CONNECT') THEN pg_database_size(d.datname) ELSE 0 END,
       age(d.datfrozenxid)
FROM pg_database d
JOIN pg_stat_database s ON s.datid = d.oid
WHERE d.datallowconn`

// The checkpointer's counters moved out of pg_stat_bgwriter in 17.
const (
	checkpointer17SQL = `SELECT num_timed, num_requested, write_time, sync_time, buffers_written FROM pg_stat_checkpointer`
	checkpointer14SQL = `SELECT checkpoints_timed, checkpoints_req, checkpoint_write_time, checkpoint_sync_time, buffers_checkpoint FROM pg_stat_bgwriter`
)

const healthReplicasSQL = `
SELECT coalesce(application_name, ''), coalesce(state, ''),
       coalesce(extract(epoch FROM replay_lag), 0)::float8,
       coalesce(pg_wal_lsn_diff(sent_lsn, replay_lsn), 0)::float8
FROM pg_stat_replication`

const healthTablesSQL = `
SELECT schemaname, relname, n_dead_tup
FROM pg_stat_user_tables
WHERE n_dead_tup > 0
ORDER BY n_dead_tup DESC
LIMIT $1`

// Snapshot runs the module's queries in one read-only transaction.
func (p PGHealth) Snapshot(ctx context.Context, tablesTopN int) (HealthSnapshot, error) {
	var s HealthSnapshot
	tx, err := p.Pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return s, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var version int
	if err := tx.QueryRow(ctx, healthServerSQL).Scan(&s.Server.InRecovery, &s.Server.StartTime,
		&s.Server.MaxConnections, &s.Server.Connections, &s.Server.AutovacuumWorkers, &version, &s.ReplayDelaySeconds); err != nil {
		return s, err
	}

	rows, err := tx.Query(ctx, healthDatabasesSQL)
	if err != nil {
		return s, err
	}
	s.Databases, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (HealthDatabase, error) {
		var d HealthDatabase
		err := r.Scan(&d.Datname, &d.XactCommit, &d.XactRollback, &d.BlksRead, &d.BlksHit, &d.TempBytes,
			&d.Deadlocks, &d.Conflicts, &d.SizeBytes, &d.FrozenXIDAge)
		return d, err
	})
	if err != nil {
		return s, err
	}

	cpSQL := checkpointer14SQL
	if version >= 170000 {
		cpSQL = checkpointer17SQL
	}
	cp := &s.Checkpoints
	if err := tx.QueryRow(ctx, cpSQL).Scan(&cp.Timed, &cp.Requested, &cp.WriteMillis, &cp.SyncMillis, &cp.BuffersWritten); err != nil {
		return s, err
	}

	rows, err = tx.Query(ctx, healthReplicasSQL)
	if err != nil {
		return s, err
	}
	s.Replicas, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (HealthReplica, error) {
		var x HealthReplica
		err := r.Scan(&x.ApplicationName, &x.State, &x.ReplayLagSeconds, &x.ReplayLagBytes)
		return x, err
	})
	if err != nil {
		return s, err
	}

	rows, err = tx.Query(ctx, healthTablesSQL, tablesTopN)
	if err != nil {
		return s, err
	}
	s.DeadTupleTables, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (HealthTable, error) {
		var t HealthTable
		err := r.Scan(&t.Schema, &t.Table, &t.DeadTuples)
		return t, err
	})
	return s, err
}
