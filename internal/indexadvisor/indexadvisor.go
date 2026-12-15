// Package indexadvisor proposes an index for one query and shows the
// planner's cost estimate with and without it.
//
// It asks PostgreSQL itself: EXPLAIN (GENERIC_PLAN) plans the query as
// pg_stat_monitor stores it, with $1 in place of values, and the hypopg
// extension makes the planner consider an index that does not exist.
// Nothing is created and the query is never executed.
package indexadvisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// minVersion is the first release with EXPLAIN (GENERIC_PLAN).
const minVersion = 160000

const (
	// maxScans and maxCandidates bound the work of one request: each
	// candidate is one EXPLAIN.
	maxScans      = 3
	maxCandidates = 8
	// maxEqualities bounds the width of a proposed index.
	maxEqualities = 3
	// worthwhile: the estimated cost must drop to at most this share of
	// the original for an index to be proposed. Every index slows writes,
	// so a small gain is not worth one.
	worthwhile = 0.8
	// widerGain: a wider index must save at least this share of the
	// original cost more than a narrower one to be preferred.
	widerGain = 0.05
)

// Statuses of a Result.
const (
	Suggested     = "suggested"      // Index is set
	NoImprovement = "no_improvement" // candidates were tried; none helps enough
	NoCandidate   = "no_candidate"   // no filtered sequential scan an index could answer
)

// Result is the advice for one query.
type Result struct {
	// Target is the server's name with --config.targets.
	Target  string `json:"target,omitempty"`
	QueryID string `json:"queryid"`
	Datname string `json:"datname"`
	Status  string `json:"status" jsonschema:"suggested; no_improvement (candidates were tried, none lowers the estimate enough); or no_candidate (no filtered sequential scan that a btree index could answer)"`
	Reason  string `json:"reason" jsonschema:"the conclusion in one sentence"`
	Index   *Index `json:"index,omitempty"`
	// CostBefore and CostAfter are the plan's total cost, in the planner's
	// own unit: useful as a ratio, not as a time.
	CostBefore float64     `json:"cost_before" jsonschema:"planner's estimated total cost of the query now; arbitrary units, not milliseconds"`
	CostAfter  float64     `json:"cost_after,omitempty" jsonschema:"planner's estimated total cost with the proposed index"`
	Tried      []Candidate `json:"tried" jsonschema:"every index considered"`
	Notes      []string    `json:"notes,omitempty"`
}

// Index is a proposed index.
type Index struct {
	Table     string   `json:"table"`
	Columns   []string `json:"columns"`
	DDL       string   `json:"ddl" jsonschema:"statement that would create the index; nothing has been created"`
	SizeBytes int64    `json:"estimated_size_bytes"`
}

// Candidate is one index the planner was shown.
type Candidate struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
	Cost    float64  `json:"cost" jsonschema:"planner's estimated total cost of the query with this index"`
	Used    bool     `json:"used" jsonschema:"whether the planner would use the index"`
	ddl     string
	size    int64
}

// UnavailableError means the advisor cannot work on this server as it is set
// up. The message says what to change.
type UnavailableError struct{ msg string }

func (e UnavailableError) Error() string { return e.msg }

// QueryError means this query cannot be planned; another one may be.
type QueryError struct{ msg string }

func (e QueryError) Error() string { return e.msg }

// Advisor proposes indexes for the queries of one server.
type Advisor struct {
	config  *pgx.ConnConfig
	timeout time.Duration
	logger  *slog.Logger
	// slot admits one request at a time, so that callers of the API
	// cannot make the exporter open many connections.
	slot chan struct{}
}

// New returns an Advisor that connects with dsn, and with each query's
// own database in place of the one dsn names. Its role needs SELECT on
// the tables; see docs/index-advisor.md. A request may take at most
// timeout.
func New(dsn string, timeout time.Duration, logger *slog.Logger) (*Advisor, error) {
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if config.RuntimeParams["application_name"] == "" {
		config.RuntimeParams["application_name"] = "pgsm_exporter_index_advisor"
	}
	return &Advisor{config: config, timeout: timeout, logger: logger, slot: make(chan struct{}, 1)}, nil
}

// Suggest looks for an index that lowers the planner's cost estimate of
// the query. Errors are an UnavailableError or a QueryError.
func (a *Advisor) Suggest(ctx context.Context, q collector.QueryInfo) (Result, error) {
	// Planning checks the privileges that running would need, so an
	// UPDATE would need a role that may write. This one must not.
	if q.Command != "SELECT" {
		return Result{}, QueryError{fmt.Sprintf("only SELECT queries can be planned with read-only privileges; this is %s", orUnknown(q.Command))}
	}
	if len(q.Databases) == 0 || q.Databases[0] == "" {
		return Result{}, QueryError{"pg_stat_monitor does not say which database the query ran in"}
	}
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	select {
	case a.slot <- struct{}{}:
		defer func() { <-a.slot }()
	case <-ctx.Done():
		return Result{}, UnavailableError{"the index advisor is busy with another request; try again"}
	}

	// One connection per request: hypothetical indexes live in the
	// session, so closing it removes them whatever happened.
	config := a.config.Copy()
	config.Database = q.Databases[0]
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		a.logger.Error("index advisor cannot connect", "datname", config.Database, "err", err)
		return Result{}, UnavailableError{fmt.Sprintf("the index advisor cannot connect to database %s; the exporter's log has the reason", config.Database)}
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	}()

	s := &session{conn: conn}
	if err := s.prepare(ctx, q, a.timeout); err != nil {
		return Result{}, a.explainError(err, q)
	}
	res, err := s.suggest(ctx, q.Query)
	if err != nil {
		return Result{}, a.explainError(err, q)
	}
	res.QueryID, res.Datname = strconv.FormatInt(q.QueryID, 10), config.Database
	return res, nil
}

// Check reports why the advisor cannot work with the database its DSN
// names, or nil. Other databases can still lack hypopg.
func (a *Advisor) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, a.config.Copy())
	if err != nil {
		return fmt.Errorf("cannot connect: %w", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(ctx)
	}()
	s := &session{conn: conn}
	return s.prepare(ctx, collector.QueryInfo{Databases: []string{conn.Config().Database}}, a.timeout)
}

// explainError turns a database error into one the caller can act on.
func (a *Advisor) explainError(err error, q collector.QueryInfo) error {
	var unavailable UnavailableError
	var query QueryError
	if errors.As(err, &unavailable) || errors.As(err, &query) {
		return err
	}
	a.logger.Warn("index advisor failed", "queryid", q.QueryID, "err", err)
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "42501": // insufficient_privilege
			return QueryError{"the index advisor's role may not read this query's tables: " + pg.Message}
		case "57014", "55P03": // query_canceled, lock_not_available
			return UnavailableError{"PostgreSQL did not answer in time: " + pg.Message}
		case "42601": // syntax_error
			return QueryError{"PostgreSQL cannot parse the stored query text; it may be cut off at pg_stat_monitor.pgsm_query_max_len, or have a $n where the syntax needs a literal: " + pg.Message}
		}
		return QueryError{"PostgreSQL cannot plan the stored query text: " + pg.Message}
	}
	return UnavailableError{"the index advisor lost its connection or ran out of time"}
}

// session is one request's connection, in a read-only transaction.
type session struct {
	conn *pgx.Conn
	// hypopg is the schema of the hypopg extension, quoted.
	hypopg string
}

// prepare checks the server and starts the transaction.
func (s *session) prepare(ctx context.Context, q collector.QueryInfo, timeout time.Duration) error {
	var version int
	var superuser bool
	var schema *string
	err := s.conn.QueryRow(ctx, `
SELECT current_setting('server_version_num')::int,
       current_setting('is_superuser')::bool,
       (SELECT n.nspname FROM pg_catalog.pg_extension e
        JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
        WHERE e.extname = 'hypopg')`).Scan(&version, &superuser, &schema)
	if err != nil {
		return err
	}
	switch {
	case version < minVersion:
		return UnavailableError{fmt.Sprintf("the index advisor needs PostgreSQL 16 or later, for EXPLAIN (GENERIC_PLAN); this server is PostgreSQL %d", version/10000)}
	case superuser:
		// Planning can call functions that the query's author wrote.
		return UnavailableError{"the index advisor does not run as a superuser; give it a role with SELECT on the tables only"}
	case schema == nil:
		return UnavailableError{fmt.Sprintf("the hypopg extension is not installed in database %s; run CREATE EXTENSION hypopg there", q.Databases[0])}
	}
	s.hypopg = pgx.Identifier{*schema}.Sanitize()

	if _, err := s.conn.Exec(ctx, `BEGIN READ ONLY`); err != nil {
		return err
	}
	// EXPLAIN locks the tables like a SELECT does. Give up quickly rather
	// than queue behind a migration's lock, where others would queue too.
	_, err = s.conn.Exec(ctx, `SELECT set_config('statement_timeout', $1, true), set_config('lock_timeout', '500', true)`,
		strconv.FormatInt(timeout.Milliseconds(), 10))
	if err != nil {
		return err
	}
	// The stored text may name tables without a schema, as the
	// application's search_path allowed. pg_stat_monitor recorded where
	// they were.
	if path := searchPath(q.Relations); path != "" {
		_, err = s.conn.Exec(ctx, `SELECT set_config('search_path', $1, true)`, path)
	}
	return err
}

// searchPath lists the schemas of relations ("schema.table", with a "*"
// after views), in order of appearance.
func searchPath(relations []string) string {
	var schemas []string
	for _, r := range relations {
		schema, _, ok := strings.Cut(r, ".")
		if !ok || schema == "pg_catalog" {
			continue
		}
		if id := (pgx.Identifier{schema}).Sanitize(); !slices.Contains(schemas, id) {
			schemas = append(schemas, id)
		}
	}
	return strings.Join(schemas, ", ")
}

func (s *session) suggest(ctx context.Context, query string) (Result, error) {
	if err := s.checkSingle(ctx, query); err != nil {
		return Result{}, err
	}
	before, err := s.explain(ctx, query)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: NoCandidate, CostBefore: before.Cost, Tried: []Candidate{}}

	var candidates []Candidate
	scans := 0
	for _, scan := range before.seqScans() {
		conds := conditions(scan.Filter, scan.Alias)
		if len(conds) == 0 {
			continue
		}
		if scans++; scans > maxScans {
			break
		}
		t, err := s.table(ctx, scan.Schema, scan.Relation)
		if err != nil {
			return Result{}, err
		}
		if t.partition {
			res.Notes = appendNew(res.Notes, "Partitioned tables are not supported yet; their scans were left out.")
			continue
		}
		if t.rows <= 0 {
			res.Notes = appendNew(res.Notes, fmt.Sprintf("%s has no statistics yet; run ANALYZE on it and ask again.", t.name))
		}
		for _, columns := range columnSets(conds, t.distinct) {
			c := Candidate{Table: t.name, Columns: columns, ddl: t.ddl(columns)}
			if len(candidates) < maxCandidates && !slices.ContainsFunc(candidates, func(o Candidate) bool { return o.ddl == c.ddl }) {
				candidates = append(candidates, c)
			}
		}
	}
	if len(candidates) == 0 {
		res.Reason = "The plan has no sequential scan with a filter that a btree index could answer."
		return res, nil
	}
	for i := range candidates {
		if err := s.try(ctx, query, &candidates[i]); err != nil {
			return Result{}, err
		}
	}
	res.Tried = candidates

	best := pick(candidates, before.Cost)
	if best == nil {
		res.Status = NoImprovement
		res.Reason = "The planner would not gain enough from an index on the filtered columns: the filter probably keeps too large a share of the rows, or the table is small."
		return res, nil
	}
	res.Status, res.CostAfter = Suggested, best.Cost
	res.Index = &Index{Table: best.Table, Columns: best.Columns,
		DDL: "CREATE INDEX CONCURRENTLY ON " + best.ddl, SizeBytes: best.size}
	res.Reason = fmt.Sprintf("With an index on %s (%s) the planner's cost estimate drops from %.0f to %.0f.",
		best.Table, strings.Join(best.Columns, ", "), res.CostBefore, res.CostAfter)
	res.Notes = append(res.Notes,
		"Costs are planner estimates for typical parameter values, not a measured speedup. Test with EXPLAIN (ANALYZE, BUFFERS) on real values, and weigh the cost to writes.")
	return res, nil
}

// pick returns the candidate to propose, or nil. Narrower indexes win
// unless a wider one saves clearly more: a third column that turns a 97%
// saving into 99% is not worth the larger index.
func pick(candidates []Candidate, before float64) *Candidate {
	order := make([]*Candidate, len(candidates))
	for i := range candidates {
		order[i] = &candidates[i]
	}
	slices.SortStableFunc(order, func(a, b *Candidate) int { return len(a.Columns) - len(b.Columns) })
	var best *Candidate
	for _, c := range order {
		if !c.Used || c.Cost > worthwhile*before {
			continue
		}
		if best == nil || c.Cost < best.Cost && (len(c.Columns) == len(best.Columns) || best.Cost-c.Cost >= widerGain*before) {
			best = c
		}
	}
	return best
}

// columnSets returns the column lists to try for conds: each column
// alone, then the equalities together, then each range after them, which
// is the order a btree index can use.
func columnSets(conds []condition, distinct map[string]float64) [][]string {
	var eq, rng []string
	for _, c := range conds {
		if c.equality {
			eq = append(eq, c.column)
		} else {
			rng = append(rng, c.column)
		}
	}
	// Most distinct values first: if only some columns are worth
	// indexing, they are the ones that narrow the scan most.
	byDistinct := func(a, b string) int {
		switch {
		case distinct[a] > distinct[b]:
			return -1
		case distinct[a] < distinct[b]:
			return 1
		}
		return 0
	}
	slices.SortStableFunc(eq, byDistinct)
	slices.SortStableFunc(rng, byDistinct)
	eqs := eq[:min(len(eq), maxEqualities)]

	var sets [][]string
	if len(eqs) > 0 {
		for n := 1; n <= len(eqs); n++ {
			sets = append(sets, slices.Clone(eqs[:n]))
		}
		for _, r := range rng {
			sets = append(sets, append(slices.Clone(eqs), r))
		}
	}
	for _, r := range rng {
		sets = append(sets, []string{r})
	}
	for i := 1; i < len(eq); i++ {
		sets = append(sets, []string{eq[i]})
	}
	return sets
}

// table is what the advisor needs to know of a table.
type table struct {
	name      string // schema-qualified, quoted where needed
	partition bool
	rows      float64
	quoted    map[string]string  // column names, quoted where needed
	distinct  map[string]float64 // distinct values by column, where known
}

// ddl is the part of CREATE INDEX after ON.
func (t table) ddl(columns []string) string {
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = t.quoted[c]
	}
	return t.name + " (" + strings.Join(quoted, ", ") + ")"
}

func (s *session) table(ctx context.Context, schema, name string) (table, error) {
	t := table{quoted: map[string]string{}, distinct: map[string]float64{}}
	var oid uint32
	err := s.conn.QueryRow(ctx, `
SELECT c.oid, format('%I.%I', n.nspname, c.relname), c.relispartition, c.reltuples::float8
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relname = $2`, schema, name).Scan(&oid, &t.name, &t.partition, &t.rows)
	if err != nil {
		return t, err
	}
	// A negative n_distinct is a share of the rows.
	rows, err := s.conn.Query(ctx, `
SELECT a.attname::text, quote_ident(a.attname),
       coalesce(CASE WHEN s.n_distinct < 0 THEN -s.n_distinct * $4 ELSE s.n_distinct END, 0)::float8
FROM pg_catalog.pg_attribute a
LEFT JOIN pg_catalog.pg_stats s
       ON s.schemaname = $2 AND s.tablename = $3 AND s.attname = a.attname AND NOT s.inherited
WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped`, oid, schema, name, t.rows)
	if err != nil {
		return t, err
	}
	var column, quoted string
	var n float64
	_, err = pgx.ForEachRow(rows, []any{&column, &quoted, &n}, func() error {
		t.quoted[column], t.distinct[column] = quoted, n
		return nil
	})
	return t, err
}

// try plans query as if c existed, and fills in the outcome.
func (s *session) try(ctx context.Context, query string, c *Candidate) error {
	var name string
	err := s.conn.QueryRow(ctx,
		`SELECT h.indexname::text, `+s.hypopg+`.hypopg_relation_size(h.indexrelid)
		 FROM `+s.hypopg+`.hypopg_create_index($1) AS h`, "CREATE INDEX ON "+c.ddl).Scan(&name, &c.size)
	if err != nil {
		return fmt.Errorf("hypothetical index on %s: %w", c.ddl, err)
	}
	p, err := s.explain(ctx, query)
	if err != nil {
		return err
	}
	c.Cost, c.Used = p.Cost, p.uses(name)
	_, err = s.conn.Exec(ctx, `SELECT `+s.hypopg+`.hypopg_reset()`)
	return err
}

// plan is a node of EXPLAIN (FORMAT JSON).
type plan struct {
	NodeType  string  `json:"Node Type"`
	Schema    string  `json:"Schema"`
	Relation  string  `json:"Relation Name"`
	Alias     string  `json:"Alias"`
	Filter    string  `json:"Filter"`
	IndexName string  `json:"Index Name"`
	Cost      float64 `json:"Total Cost"`
	Plans     []plan  `json:"Plans"`
}

func (p plan) seqScans() []plan {
	var out []plan
	if p.NodeType == "Seq Scan" && p.Filter != "" && p.Schema != "pg_catalog" {
		out = append(out, p)
	}
	for _, c := range p.Plans {
		out = append(out, c.seqScans()...)
	}
	return out
}

func (p plan) uses(index string) bool {
	return p.IndexName == index || slices.ContainsFunc(p.Plans, func(c plan) bool { return c.uses(index) })
}

const explainPrefix = "EXPLAIN (GENERIC_PLAN, VERBOSE, FORMAT JSON) "

// checkSingle refuses text that holds more than one statement.
//
// query is text that some client once sent, so it must not be able to do
// more here than be planned. Preparing uses the extended protocol, which
// accepts a single statement only: anything after a semicolon is a
// syntax error. explain cannot use that protocol itself, because it would
// ask for a value for each $n; but text that passed this check is one
// EXPLAIN in the simple protocol too, as the same parser reads it.
func (s *session) checkSingle(ctx context.Context, query string) error {
	_, err := s.conn.PgConn().Prepare(ctx, "", explainPrefix+query, nil)
	return err
}

// explain plans query without running it. VERBOSE adds schemas, and the
// alias in front of every column. Call checkSingle first.
func (s *session) explain(ctx context.Context, query string) (plan, error) {
	results, err := s.conn.PgConn().Exec(ctx, explainPrefix+query).ReadAll()
	if err != nil {
		return plan{}, err
	}
	if len(results) != 1 || len(results[0].Rows) != 1 || len(results[0].Rows[0]) != 1 {
		return plan{}, QueryError{"PostgreSQL returned no plan for the stored query text"}
	}
	var out []struct{ Plan plan }
	if err := json.Unmarshal(results[0].Rows[0][0], &out); err != nil || len(out) != 1 {
		return plan{}, QueryError{"PostgreSQL returned a plan the index advisor cannot read"}
	}
	return out[0].Plan, nil
}

func appendNew(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

func orUnknown(s string) string {
	if s == "" {
		return "of unknown type"
	}
	return s
}
