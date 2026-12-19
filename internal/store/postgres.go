package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// Postgres stores history in a PostgreSQL database, in the schema pgsm.
// Where the timescaledb extension is installed, the history table becomes
// a hypertable; everything else is the same.
type Postgres struct {
	pool   *pgxpool.Pool
	logger *slog.Logger

	hypertable bool   // query_buckets is one; set by Init
	tsSchema   string // quoted schema of TimescaleDB's functions

	// boundsID remembers the ids of latency_bounds, by their text form.
	boundsID map[string]int32
}

// NewPostgres checks the DSN but does not connect yet.
func NewPostgres(dsn string, logger *slog.Logger) (*Postgres, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if _, ok := cfg.ConnConfig.RuntimeParams["application_name"]; !ok {
		cfg.ConnConfig.RuntimeParams["application_name"] = "pgsm_exporter store"
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	return &Postgres{pool: pool, logger: logger, boundsID: map[string]int32{}}, nil
}

// Close implements Backend.
func (p *Postgres) Close() { p.pool.Close() }

// initLock keeps two exporters from creating the tables at once (any
// constant works, as long as they agree on it).
const initLock = 0x7067736d // "pgsm"

// tablesSQL creates everything but the schema. The primary key is what
// makes writing a bucket twice harmless.
const tablesSQL = `
CREATE TABLE pgsm.latency_bounds (
    id     integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    bounds float8[] NOT NULL UNIQUE
);
COMMENT ON TABLE pgsm.latency_bounds IS 'Upper bounds, in seconds, of the ranges counted in query_buckets.latency_counts';

CREATE TABLE pgsm.query_buckets (
    target            text        NOT NULL,
    datname           text        NOT NULL,
    username          text        NOT NULL,
    queryid           bigint      NOT NULL,
    bucket_start      timestamptz NOT NULL,
    calls             bigint      NOT NULL,
    exec_time_seconds float8      NOT NULL,
    rows              bigint      NOT NULL,
    shared_blks_hit   bigint      NOT NULL,
    shared_blks_read  bigint      NOT NULL,
    latency_counts    bigint[],
    latency_bounds_id integer,
    PRIMARY KEY (target, datname, username, queryid, bucket_start)
);
CREATE INDEX query_buckets_bucket_start_idx ON pgsm.query_buckets (bucket_start);
COMMENT ON TABLE pgsm.query_buckets IS 'One row per query and completed pg_stat_monitor bucket, written by pgsm_exporter';

CREATE TABLE pgsm.query_texts (
    target    text        NOT NULL,
    datname   text        NOT NULL,
    queryid   bigint      NOT NULL,
    query     text        NOT NULL,
    last_seen timestamptz NOT NULL,
    PRIMARY KEY (target, datname, queryid)
);
COMMENT ON TABLE pgsm.query_texts IS 'SQL text of the queries, filled only with --store.query-text';`

// Init implements Backend.
func (p *Postgres) Init(ctx context.Context) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(initLock)); err != nil {
			return err
		}
		var schema, tables bool
		if err := tx.QueryRow(ctx, `SELECT to_regnamespace('pgsm') IS NOT NULL, to_regclass('pgsm.query_buckets') IS NOT NULL`).
			Scan(&schema, &tables); err != nil {
			return err
		}
		// Create only what is missing: CREATE ... IF NOT EXISTS needs the
		// privilege to create even when there is nothing to do.
		if !schema {
			if _, err := tx.Exec(ctx, `CREATE SCHEMA pgsm`); err != nil {
				return fmt.Errorf("create schema pgsm: %w", err)
			}
		}
		if err := p.findTimescale(ctx, tx); err != nil {
			return err
		}
		if !tables {
			if _, err := tx.Exec(ctx, tablesSQL); err != nil {
				return fmt.Errorf("create tables: %w", err)
			}
			if p.tsSchema != "" {
				p.makeHypertable(ctx, tx)
			}
		}
		p.hypertable = false
		if p.tsSchema == "" {
			return nil
		}
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM timescaledb_information.hypertables
			WHERE hypertable_schema = 'pgsm' AND hypertable_name = 'query_buckets')`).Scan(&p.hypertable)
	})
}

// findTimescale sets tsSchema, or leaves it empty without the extension.
func (p *Postgres) findTimescale(ctx context.Context, tx pgx.Tx) error {
	var schema string
	err := tx.QueryRow(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname = 'timescaledb'`).Scan(&schema)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		p.tsSchema = ""
		return nil
	case err != nil:
		return err
	}
	p.tsSchema = pgx.Identifier{schema}.Sanitize()
	return nil
}

// makeHypertable converts the new, empty history table. Each step runs in
// a savepoint: the store also works without it, only less efficiently.
func (p *Postgres) makeHypertable(ctx context.Context, tx pgx.Tx) {
	step := func(what string, sql ...string) bool {
		err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
			for _, q := range sql {
				if _, err := sp.Exec(ctx, q); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			p.logger.Warn("history store: "+what+" failed; carrying on without it", "err", err)
		}
		return err == nil
	}
	if !step("creating the hypertable", fmt.Sprintf(
		`SELECT %[1]s.create_hypertable('pgsm.query_buckets', %[1]s.by_range('bucket_start', INTERVAL '1 day'), create_default_indexes => false)`, p.tsSchema)) {
		return
	}
	// Compression is in TimescaleDB's Community edition, not in the
	// Apache 2 one that some distributions and providers ship.
	var license string
	if err := tx.QueryRow(ctx, `SELECT coalesce(current_setting('timescaledb.license', true), '')`).Scan(&license); err != nil || license != "timescale" {
		return
	}
	step("turning on compression",
		`ALTER TABLE pgsm.query_buckets SET (timescaledb.enable_columnstore, timescaledb.segmentby = 'target',
			timescaledb.orderby = 'datname, username, queryid, bucket_start')`,
		fmt.Sprintf(`CALL %s.add_columnstore_policy('pgsm.query_buckets', after => INTERVAL '2 days')`, p.tsSchema))
}

const insertBucketSQL = `
INSERT INTO pgsm.query_buckets (target, datname, username, queryid, bucket_start, calls, exec_time_seconds,
    rows, shared_blks_hit, shared_blks_read, latency_counts, latency_bounds_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT DO NOTHING`

const upsertTextSQL = `
INSERT INTO pgsm.query_texts AS t (target, datname, queryid, query, last_seen)
VALUES ($1, $2, $3, $4, now())
ON CONFLICT (target, datname, queryid) DO UPDATE SET last_seen = excluded.last_seen`

// Write implements Backend.
func (p *Postgres) Write(ctx context.Context, b Batch) (int64, error) {
	var added int64
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		boundsID, err := p.bounds(ctx, tx, b.Bounds)
		if err != nil {
			return err
		}
		// One round trip for the whole batch.
		var q pgx.Batch
		for _, s := range b.Stats {
			var counts []int64
			var id *int32
			if len(s.Resp) > 0 && len(s.Resp) == len(b.Bounds) {
				counts, id = s.Resp, &boundsID
			}
			q.Queue(insertBucketSQL, b.Target, s.Datname, s.Username, s.QueryID, s.LastBucket, s.Calls,
				s.ExecTimeMillis/1000, s.Rows, s.SharedBlksHit, s.SharedBlksRead, counts, id).
				Exec(func(tag pgconn.CommandTag) error { added += tag.RowsAffected(); return nil })
		}
		for _, t := range b.Texts {
			q.Queue(upsertTextSQL, b.Target, t.Datname, t.QueryID, t.Query)
		}
		return tx.SendBatch(ctx, &q).Close()
	})
	if err != nil {
		// The cached id may come from a transaction that was rolled back.
		clear(p.boundsID)
		return 0, classify(err)
	}
	return added, nil
}

// bounds returns the id of a set of histogram bounds, adding it if new.
func (p *Postgres) bounds(ctx context.Context, tx pgx.Tx, bounds []float64) (int32, error) {
	if len(bounds) == 0 {
		return 0, nil
	}
	key := fmt.Sprint(bounds)
	if id, ok := p.boundsID[key]; ok {
		return id, nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO pgsm.latency_bounds (bounds) VALUES ($1) ON CONFLICT DO NOTHING`, bounds); err != nil {
		return 0, err
	}
	var id int32
	if err := tx.QueryRow(ctx, `SELECT id FROM pgsm.latency_bounds WHERE bounds = $1`, bounds).Scan(&id); err != nil {
		return 0, err
	}
	p.boundsID[key] = id
	return id, nil
}

// classify marks the errors that the same rows would cause again: bad
// data (class 22) and violated constraints (23).
func classify(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && len(pg.Code) == 5 && (pg.Code[:2] == "22" || pg.Code[:2] == "23") {
		return PermanentError{err}
	}
	return err
}

// loadSQL reads the rows of the busiest queries of each slot. date_bin
// with this origin cuts time as time.Truncate(SlotLength) does in Go.
const loadSQL = `
WITH b AS (
    SELECT *, date_bin($5::interval, bucket_start, timestamptz '2000-01-01 00:00:00+00') AS slot
    FROM pgsm.query_buckets
    WHERE target = $1 AND bucket_start >= $2 AND bucket_start < $3
),
busiest AS (
    SELECT slot, datname, username, queryid
    FROM (
        SELECT slot, datname, username, queryid,
               row_number() OVER (PARTITION BY slot ORDER BY sum(exec_time_seconds) DESC) AS n
        FROM b
        GROUP BY slot, datname, username, queryid
    ) ranked
    WHERE n <= $4
)
SELECT slot, datname, username, queryid, calls, exec_time_seconds, rows, shared_blks_hit, shared_blks_read,
       CASE WHEN latency_bounds_id = (SELECT id FROM pgsm.latency_bounds WHERE bounds = $6) THEN latency_counts END
FROM b JOIN busiest USING (slot, datname, username, queryid)
ORDER BY slot, datname, username, queryid`

// Load implements Backend. It adds up the buckets of a slot here, rather
// than in SQL, because PostgreSQL has no element-wise sum of arrays.
func (p *Postgres) Load(ctx context.Context, h History) ([]collector.QueryStat, error) {
	rows, err := p.pool.Query(ctx, loadSQL, h.Target, h.From, h.Before, h.PerSlot, collector.SlotLength, h.Bounds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []collector.QueryStat
	for rows.Next() {
		var s collector.QueryStat
		var seconds float64
		if err := rows.Scan(&s.LastBucket, &s.Datname, &s.Username, &s.QueryID, &s.Calls, &seconds,
			&s.Rows, &s.SharedBlksHit, &s.SharedBlksRead, &s.Resp); err != nil {
			return nil, err
		}
		s.ExecTimeMillis = seconds * 1000
		if len(out) == 0 || !sameSlot(out[len(out)-1], s) {
			out = append(out, s)
			continue
		}
		// Rows of one query and slot follow each other.
		last := &out[len(out)-1]
		last.Calls += s.Calls
		last.ExecTimeMillis += s.ExecTimeMillis
		last.Rows += s.Rows
		last.SharedBlksHit += s.SharedBlksHit
		last.SharedBlksRead += s.SharedBlksRead
		if len(last.Resp) != len(s.Resp) {
			last.Resp = nil // one bucket has no usable histogram, so the slot has none
		}
		for i := range last.Resp {
			last.Resp[i] += s.Resp[i]
		}
	}
	return out, rows.Err()
}

func sameSlot(a, b collector.QueryStat) bool {
	return a.LastBucket.Equal(b.LastBucket) && a.Datname == b.Datname && a.Username == b.Username && a.QueryID == b.QueryID
}

// Expire implements Backend.
func (p *Postgres) Expire(ctx context.Context, before time.Time) error {
	if p.hypertable {
		// Drops whole chunks, so up to a day more than asked for is kept.
		// Done here rather than with a retention policy, which the Apache
		// 2 edition lacks and which would not follow the flag.
		if _, err := p.pool.Exec(ctx, fmt.Sprintf(`SELECT %s.drop_chunks('pgsm.query_buckets', older_than => $1::timestamptz)`, p.tsSchema), before); err != nil {
			return err
		}
	} else if _, err := p.pool.Exec(ctx, `DELETE FROM pgsm.query_buckets WHERE bucket_start < $1`, before); err != nil {
		return err
	}
	_, err := p.pool.Exec(ctx, `DELETE FROM pgsm.query_texts WHERE last_seen < $1`, before)
	return err
}
