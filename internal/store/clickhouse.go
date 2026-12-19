package store

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// ClickHouse stores history in a ClickHouse database over its HTTP
// interface, so it needs no driver.
type ClickHouse struct {
	base     url.URL // without credentials, so errors can show it
	user     string
	password string
	db       string
	client   *http.Client

	// written holds the targets whose last write succeeded: their next
	// batch can only have new rows. Any other batch may repeat rows, from
	// before a restart or from a write that failed half way.
	written map[string]bool
}

// validDatabase keeps the database name usable in SQL without quoting.
var validDatabase = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

// NewClickHouse takes http[s]://user:password@host:8123/database; the
// database defaults to pgsm. It does not connect yet.
func NewClickHouse(rawURL string) (*ClickHouse, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		// url.Error repeats the URL, with its password.
		return nil, errors.New("not a valid URL; special characters in the password must be percent-encoded")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("want http://user:password@host:8123/database, or https")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("the URL takes no parameters, only http[s]://user:password@host:port/database")
	}
	c := &ClickHouse{db: strings.Trim(u.Path, "/"), client: &http.Client{}, written: map[string]bool{}}
	if c.db == "" {
		c.db = "pgsm"
	}
	if !validDatabase.MatchString(c.db) {
		return nil, fmt.Errorf("database name %q must be letters, digits and '_'", c.db)
	}
	if u.User != nil {
		c.user = u.User.Username()
		c.password, _ = u.User.Password()
	}
	c.base = url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/"}
	return c, nil
}

// Close implements Backend.
func (c *ClickHouse) Close() { c.client.CloseIdleConnections() }

// Database returns the name of the database the tables are in.
func (c *ClickHouse) Database() string { return c.db }

// ServerError is an error that ClickHouse itself reported.
type ServerError struct {
	Code    int // 0 if unknown
	Message string
}

func (e *ServerError) Error() string { return "ClickHouse: " + e.Message }

// do runs one statement. Values go in params, as {name:Type} in the SQL,
// and rows to insert in body. "$db" in the SQL stands for the database.
func (c *ClickHouse) do(ctx context.Context, sql string, params map[string]string, body []byte) (*http.Response, error) {
	q := url.Values{
		"query": {strings.ReplaceAll(sql, "$db", c.db)},
		// Report errors in the status, not in the middle of a result.
		"wait_end_of_query": {"1"},
		// Inserts are buffered by default in newer versions; here each
		// one is a large batch already, and must be on disk when it
		// returns.
		"async_insert": {"0"},
		"output_format_json_quote_64bit_integers": {"0"},
	}
	for k, v := range params {
		q.Set("param_"+k, v)
	}
	u := c.base
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if c.user != "" {
		req.SetBasicAuth(c.user, c.password)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the URL, which holds the whole statement
		}
		return nil, fmt.Errorf("%s: %w", c.base.Host, err)
	}
	code := resp.Header.Get("X-ClickHouse-Exception-Code")
	if resp.StatusCode == http.StatusOK && code == "" {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
	e := &ServerError{Message: strings.TrimSpace(string(msg))}
	e.Code, _ = strconv.Atoi(code)
	if e.Message == "" {
		e.Message = resp.Status
	}
	return nil, e
}

// exec runs a statement that returns no rows.
func (c *ClickHouse) exec(ctx context.Context, sql string, params map[string]string, body []byte) (http.Header, error) {
	resp, err := c.do(ctx, sql, params, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	rest, err := io.ReadAll(io.LimitReader(resp.Body, 1000))
	if err == nil && len(bytes.TrimSpace(rest)) > 0 {
		err = &ServerError{Message: strings.TrimSpace(string(rest))}
	}
	return resp.Header, err
}

// selectRows runs a SELECT and calls add with each row, as JSON.
func (c *ClickHouse) selectRows(ctx context.Context, sql string, params map[string]string, add func(row []byte) error) error {
	resp, err := c.do(ctx, sql+" FORMAT JSONEachRow", params, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if err := add(sc.Bytes()); err != nil {
			return fmt.Errorf("unexpected row %.200q: %w", sc.Bytes(), err)
		}
	}
	return sc.Err()
}

// ClickHouse has no unique keys. ReplacingMergeTree removes rows with the
// same sorting key when it merges parts, at some later time; a SELECT with
// FINAL never sees them. Weekly partitions let Expire drop old history
// without rewriting the rest.
const bucketsTableSQL = `
CREATE TABLE IF NOT EXISTS $db.query_buckets (
    target            LowCardinality(String),
    datname           LowCardinality(String),
    username          LowCardinality(String),
    queryid           Int64,
    bucket_start      DateTime64(6, 'UTC'),
    calls             Int64,
    exec_time_seconds Float64,
    rows              Int64,
    shared_blks_hit   Int64,
    shared_blks_read  Int64,
    latency_counts    Array(Int64),
    latency_bounds    Array(Float64) COMMENT 'Upper bounds, in seconds, of the ranges in latency_counts'
)
ENGINE = ReplacingMergeTree
PARTITION BY toMonday(bucket_start)
ORDER BY (target, datname, username, queryid, bucket_start)
COMMENT 'One row per query and completed pg_stat_monitor bucket, written by pgsm_exporter'`

const textsTableSQL = `
CREATE TABLE IF NOT EXISTS $db.query_texts (
    target    LowCardinality(String),
    datname   LowCardinality(String),
    queryid   Int64,
    query     String,
    last_seen DateTime('UTC')
)
ENGINE = ReplacingMergeTree(last_seen)
ORDER BY (target, datname, queryid)
COMMENT 'SQL text of the queries, filled only with --store.query-text'`

// Tables returns how many of the two tables exist.
func (c *ClickHouse) Tables(ctx context.Context) (int, error) {
	var r struct{ N int }
	err := c.selectRows(ctx, `SELECT count() AS N FROM system.tables WHERE database = {db:String} AND name IN ('query_buckets', 'query_texts')`,
		map[string]string{"db": c.db}, func(row []byte) error { return json.Unmarshal(row, &r) })
	return r.N, err
}

// Init implements Backend. It creates only what is missing, so on a
// cluster the tables can be created by hand, with a replicated engine.
func (c *ClickHouse) Init(ctx context.Context) error {
	clear(c.written)
	n, err := c.Tables(ctx)
	if err != nil || n == 2 {
		return err
	}
	var r struct{ N int }
	if err := c.selectRows(ctx, `SELECT count() AS N FROM system.databases WHERE name = {db:String}`,
		map[string]string{"db": c.db}, func(row []byte) error { return json.Unmarshal(row, &r) }); err != nil {
		return err
	}
	statements := []string{bucketsTableSQL, textsTableSQL}
	if r.N == 0 {
		statements = append([]string{`CREATE DATABASE IF NOT EXISTS $db`}, statements...)
	}
	for _, sql := range statements {
		if _, err := c.exec(ctx, sql, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// floats are histogram bounds. JSON has no infinity, but ClickHouse reads
// and writes it as a string.
type floats []float64

func (f floats) strings() []string {
	out := make([]string, len(f))
	for i, v := range f {
		out[i] = strings.TrimPrefix(strings.ToLower(strconv.FormatFloat(v, 'g', -1, 64)), "+")
	}
	return out
}

// chRow is one row of query_buckets, as JSONEachRow.
type chRow struct {
	Target          string   `json:"target"`
	Datname         string   `json:"datname"`
	Username        string   `json:"username"`
	QueryID         int64    `json:"queryid"`
	BucketStart     string   `json:"bucket_start"`
	Calls           int64    `json:"calls"`
	ExecTimeSeconds float64  `json:"exec_time_seconds"`
	Rows            int64    `json:"rows"`
	SharedBlksHit   int64    `json:"shared_blks_hit"`
	SharedBlksRead  int64    `json:"shared_blks_read"`
	LatencyCounts   []int64  `json:"latency_counts"`
	LatencyBounds   []string `json:"latency_bounds"`
}

const insertBucketsSQL = `
INSERT INTO $db.query_buckets
SELECT * FROM input('target String, datname String, username String, queryid Int64, bucket_start DateTime64(6, \'UTC\'),
    calls Int64, exec_time_seconds Float64, rows Int64, shared_blks_hit Int64, shared_blks_read Int64,
    latency_counts Array(Int64), latency_bounds Array(Float64)')`

// onlyNewSQL leaves out rows that are stored already. ReplacingMergeTree
// would remove them in the end; this keeps queries without FINAL right.
const onlyNewSQL = `
WHERE (datname, username, queryid, bucket_start) NOT IN (
    SELECT datname, username, queryid, bucket_start FROM $db.query_buckets
    WHERE target = {target:String} AND bucket_start BETWEEN {from:DateTime64(6, 'UTC')} AND {to:DateTime64(6, 'UTC')})`

func chTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05.000000") }

// Write implements Backend.
func (c *ClickHouse) Write(ctx context.Context, b Batch) (int64, error) {
	if len(b.Stats) == 0 {
		return 0, nil
	}
	onlyNew := !c.written[b.Target]
	delete(c.written, b.Target) // until this write has succeeded

	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	bounds := floats(b.Bounds).strings()
	from, to := b.Stats[0].LastBucket, b.Stats[0].LastBucket
	for _, s := range b.Stats {
		if s.LastBucket.Before(from) {
			from = s.LastBucket
		}
		if s.LastBucket.After(to) {
			to = s.LastBucket
		}
		r := chRow{Target: b.Target, Datname: s.Datname, Username: s.Username, QueryID: s.QueryID, BucketStart: chTime(s.LastBucket),
			Calls: s.Calls, ExecTimeSeconds: s.ExecTimeMillis / 1000, Rows: s.Rows, SharedBlksHit: s.SharedBlksHit, SharedBlksRead: s.SharedBlksRead,
			LatencyCounts: []int64{}, LatencyBounds: []string{}}
		if len(s.Resp) > 0 && len(s.Resp) == len(bounds) {
			r.LatencyCounts, r.LatencyBounds = s.Resp, bounds
		}
		if err := enc.Encode(r); err != nil {
			return 0, PermanentError{err}
		}
	}
	sql := insertBucketsSQL
	params := map[string]string{}
	if onlyNew {
		sql += onlyNewSQL
		params = map[string]string{"target": b.Target, "from": chTime(from), "to": chTime(to)}
	}
	header, err := c.exec(ctx, sql+" FORMAT JSONEachRow", params, body.Bytes())
	if err != nil {
		return 0, chClassify(err)
	}
	added := writtenRows(header, int64(len(b.Stats)))

	if len(b.Texts) > 0 {
		body.Reset()
		seen := time.Now().UTC().Format(time.DateTime)
		for _, t := range b.Texts {
			if err := enc.Encode(map[string]any{"target": b.Target, "datname": t.Datname, "queryid": t.QueryID, "query": t.Query, "last_seen": seen}); err != nil {
				return added, PermanentError{err}
			}
		}
		if _, err := c.exec(ctx, `INSERT INTO $db.query_texts FORMAT JSONEachRow`, nil, body.Bytes()); err != nil {
			return added, chClassify(err)
		}
	}
	c.written[b.Target] = true
	return added, nil
}

// writtenRows reads the number of inserted rows from the summary that
// ClickHouse sends with each response.
func writtenRows(h http.Header, fallback int64) int64 {
	var sum struct {
		Written string `json:"written_rows"`
	}
	if json.Unmarshal([]byte(h.Get("X-ClickHouse-Summary")), &sum) == nil {
		if n, err := strconv.ParseInt(sum.Written, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

// chClassify marks the errors that the same rows would cause again:
// ClickHouse's codes for input it cannot parse or convert.
func chClassify(err error) error {
	var e *ServerError
	if errors.As(err, &e) {
		switch e.Code {
		case 6, 26, 27, 41, 53, 72, 117:
			return PermanentError{err}
		}
	}
	return err
}

// The aliases differ from the column names, because ClickHouse would
// otherwise use the sums inside the other expressions.
const chLoadSQL = `
SELECT toUnixTimestamp(toStartOfInterval(bucket_start, toIntervalSecond({slot:UInt32}))) AS Slot,
       datname AS Datname, username AS Username, queryid AS QueryID,
       sum(calls) AS Calls, sum(exec_time_seconds) AS Seconds, sum(rows) AS Rows,
       sum(shared_blks_hit) AS Hit, sum(shared_blks_read) AS Read,
       if(min(latency_bounds = {bounds:Array(Float64)}), sumForEach(latency_counts), []) AS Resp
FROM $db.query_buckets FINAL
WHERE target = {target:String} AND bucket_start >= {from:DateTime64(6, 'UTC')} AND bucket_start < {before:DateTime64(6, 'UTC')}
GROUP BY Slot, Datname, Username, QueryID
ORDER BY Slot, Seconds DESC
LIMIT {n:UInt32} BY Slot`

// Load implements Backend.
func (c *ClickHouse) Load(ctx context.Context, h History) ([]collector.QueryStat, error) {
	var out []collector.QueryStat
	err := c.selectRows(ctx, chLoadSQL, map[string]string{
		"slot": strconv.Itoa(int(collector.SlotLength.Seconds())), "bounds": "[" + strings.Join(floats(h.Bounds).strings(), ",") + "]",
		"target": h.Target, "from": chTime(h.From), "before": chTime(h.Before), "n": strconv.Itoa(h.PerSlot),
	}, func(row []byte) error {
		var r struct {
			Slot                            int64
			Datname, Username               string
			QueryID, Calls, Rows, Hit, Read int64
			Seconds                         float64
			Resp                            []int64
		}
		if err := json.Unmarshal(row, &r); err != nil {
			return err
		}
		s := collector.QueryStat{Datname: r.Datname, Username: r.Username, QueryID: r.QueryID, LastBucket: time.Unix(r.Slot, 0),
			Calls: r.Calls, ExecTimeMillis: r.Seconds * 1000, Rows: r.Rows, SharedBlksHit: r.Hit, SharedBlksRead: r.Read}
		if len(r.Resp) > 0 {
			s.Resp = r.Resp
		}
		out = append(out, s)
		return nil
	})
	return out, err
}

// Expire implements Backend. It drops the weeks that are entirely older
// than before, so up to a week more than asked for is kept. Partitions are
// pruned, so while there is nothing to drop this reads nothing.
func (c *ClickHouse) Expire(ctx context.Context, before time.Time) error {
	day := before.UTC().Format(time.DateOnly)
	var weeks []string
	err := c.selectRows(ctx, `SELECT DISTINCT toMonday(bucket_start) AS Week FROM $db.query_buckets WHERE bucket_start < toMonday({before:Date})`,
		map[string]string{"before": day}, func(row []byte) error {
			var r struct{ Week string }
			err := json.Unmarshal(row, &r)
			weeks = append(weeks, r.Week)
			return err
		})
	if err != nil {
		return err
	}
	for _, w := range weeks {
		if _, err := c.exec(ctx, `ALTER TABLE $db.query_buckets DROP PARTITION '`+w+`'`, nil, nil); err != nil {
			return err
		}
	}
	// ALTER ... DELETE rewrites data, so look first. The lighter DELETE FROM
	// needs one more privilege in older versions.
	var old struct{ N int }
	params := map[string]string{"before": before.UTC().Format(time.DateTime)}
	if err := c.selectRows(ctx, `SELECT count() AS N FROM $db.query_texts WHERE last_seen < {before:DateTime('UTC')}`, params,
		func(row []byte) error { return json.Unmarshal(row, &old) }); err != nil || old.N == 0 {
		return err
	}
	_, err = c.exec(ctx, `ALTER TABLE $db.query_texts DELETE WHERE last_seen < toDateTime('`+params["before"]+`', 'UTC') SETTINGS mutations_sync = 1`, nil, nil)
	return err
}

// Server returns ClickHouse's version and the user the URL logs in as.
func (c *ClickHouse) Server(ctx context.Context) (version, user string, err error) {
	var r struct{ Version, User string }
	err = c.selectRows(ctx, `SELECT version() AS Version, currentUser() AS User`, nil, func(row []byte) error { return json.Unmarshal(row, &r) })
	return r.Version, r.User, err
}

// MissingGrants returns the privileges the user lacks on the database.
func (c *ClickHouse) MissingGrants(ctx context.Context, privileges ...string) ([]string, error) {
	var missing []string
	for _, p := range privileges {
		resp, err := c.do(ctx, `CHECK GRANT `+p+` ON $db.*`, nil, nil)
		if err != nil {
			return nil, err
		}
		answer, err := io.ReadAll(io.LimitReader(resp.Body, 10))
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(answer)) != "1" {
			missing = append(missing, p)
		}
	}
	return missing, nil
}
