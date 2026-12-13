// Package api serves a small read-only JSON API next to /metrics, so a
// dashboard can show the SQL behind a queryid label without putting
// query text in labels.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/advisor"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/compare"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/indexadvisor"
)

// Lookup finds one query in pg_stat_monitor; collector.PGSource
// implements it.
type Lookup interface {
	QueryInfo(ctx context.Context, queryID int64) (collector.QueryInfo, bool, error)
}

// Tracker lists the queries the exporter tracks and copies its state;
// *collector.Collector implements it.
type Tracker interface {
	TopQueries(n int) []collector.TrackedQuery
	Snapshot(n int) collector.Snapshot
}

// Comparer compares queries between two windows or two releases;
// *collector.Collector implements it. A Tracker without it cannot
// compare.
type Comparer interface {
	CompareWindows(window, offset time.Duration) (collector.Comparison, error)
	CompareValues(before, after string) (collector.Comparison, error)
	CompareValuesHeld() ([]collector.ComparedValue, error)
}

// CompareParams selects a comparison. With Before and After set, it
// compares those two values of --pgsm.compare-by; otherwise the last
// Window against the same window Offset earlier.
type CompareParams struct {
	Window, Offset time.Duration
	Before, After  string
	// Datname and Username, when set, keep only the queries of that
	// database or user, before ranking and counting.
	Datname, Username string
	compare.Options
}

// Default comparison windows.
const (
	DefaultCompareWindow = time.Hour
	DefaultCompareOffset = 24 * time.Hour
)

// Compare runs a comparison. Errors wrap collector.ErrCompareDisabled,
// collector.ErrCompareByUnset, collector.ErrNoData or a
// collector.NotCoveredError, or say what is wrong with p.
func (q *Queries) Compare(p CompareParams) (compare.Result, error) {
	c, ok := q.tracker.(Comparer)
	if !ok {
		return compare.Result{}, collector.ErrCompareDisabled
	}
	if (p.Before == "") != (p.After == "") {
		return compare.Result{}, errBadRequest("give both before and after, or neither")
	}
	var cmpn collector.Comparison
	var err error
	if p.Before != "" {
		cmpn, err = c.CompareValues(p.Before, p.After)
	} else {
		if p.Window == 0 {
			p.Window = DefaultCompareWindow
		}
		if p.Offset == 0 {
			p.Offset = DefaultCompareOffset
		}
		cmpn, err = c.CompareWindows(p.Window, p.Offset)
	}
	if err != nil {
		return compare.Result{}, err
	}
	if p.Datname != "" || p.Username != "" {
		rows := cmpn.Rows[:0:0]
		for _, r := range cmpn.Rows {
			if (p.Datname == "" || r.Datname == p.Datname) && (p.Username == "" || r.Username == p.Username) {
				rows = append(rows, r)
			}
		}
		cmpn.Rows = rows
	}
	res := compare.Analyze(cmpn, p.Options)
	res.Target = q.target
	return res, nil
}

// CompareValuesHeld lists the values of --pgsm.compare-by the exporter
// holds, newest first.
func (q *Queries) CompareValuesHeld() ([]collector.ComparedValue, error) {
	c, ok := q.tracker.(Comparer)
	if !ok {
		return nil, collector.ErrCompareDisabled
	}
	return c.CompareValuesHeld()
}

// BadRequestError is a comparison request that cannot be answered as
// asked; the message says why.
type BadRequestError struct{ msg string }

func (e BadRequestError) Error() string { return e.msg }

func errBadRequest(msg string) error { return BadRequestError{msg} }

// Errors from Queries.Get.
var (
	// ErrNotFound: pg_stat_monitor does not retain the queryid and it was
	// not looked up before.
	ErrNotFound = errors.New("queryid not in pg_stat_monitor's retained buckets (pgsm_max_buckets x pgsm_bucket_time) and not looked up before")
	// ErrUnavailable: PostgreSQL could not be read and the queryid is not
	// cached.
	ErrUnavailable = errors.New("cannot read pg_stat_monitor")
)

// Queries answers questions about tracked queries. It is shared by the
// JSON API and the MCP server, so both see the same cache.
type Queries struct {
	lookup  Lookup
	tracker Tracker
	timeout time.Duration
	logger  *slog.Logger
	cache   *cache
	// regression holds the thresholds the snapshot report uses to find
	// regressed queries; zero fields take compare's defaults.
	regression compare.Options
	// target names the server in reports; "" for a single one.
	target string
	// indexes proposes indexes; nil when it is not configured.
	indexes IndexAdvisor
}

// NewQueries returns a Queries. Each lookup may spend at most timeout in
// SQL.
func NewQueries(lookup Lookup, tracker Tracker, timeout time.Duration, logger *slog.Logger) *Queries {
	return &Queries{lookup: lookup, tracker: tracker, timeout: timeout, logger: logger, cache: newCache(1000)}
}

// SetRegressionThresholds sets the calls each window needs and the
// latency change that counts as regressed, for the snapshot report's
// query.regression findings. Zero keeps compare's default (100 calls,
// 2x). Call it before serving.
func (q *Queries) SetRegressionThresholds(minCalls int64, factor float64) {
	q.regression.MinCalls, q.regression.Factor = minCalls, factor
}

// SetTarget names the server, as in --config.targets, so the report and
// comparisons say which one they are about. Call it before serving.
func (q *Queries) SetTarget(name string) { q.target = name }

// IndexAdvisor proposes an index for a query; *indexadvisor.Advisor
// implements it.
type IndexAdvisor interface {
	Suggest(ctx context.Context, q collector.QueryInfo) (indexadvisor.Result, error)
}

// ErrIndexAdvisorDisabled means no connection for the index advisor is
// configured.
var ErrIndexAdvisorDisabled = errors.New("the index advisor is off: set --advisor.index-dsn, or index_advisor for the target")

// SetIndexAdvisor turns SuggestIndex on. Call it before serving.
func (q *Queries) SetIndexAdvisor(a IndexAdvisor) { q.indexes = a }

// HasIndexAdvisor reports whether SuggestIndex can answer.
func (q *Queries) HasIndexAdvisor() bool { return q.indexes != nil }

// SuggestIndex looks for an index that would help the query. Errors are
// ErrIndexAdvisorDisabled, those of Get, an indexadvisor.UnavailableError
// or an indexadvisor.QueryError.
func (q *Queries) SuggestIndex(ctx context.Context, id int64) (indexadvisor.Result, error) {
	if q.indexes == nil {
		return indexadvisor.Result{}, ErrIndexAdvisorDisabled
	}
	info, _, err := q.Get(ctx, id)
	if err != nil {
		return indexadvisor.Result{}, err
	}
	res, err := q.indexes.Suggest(ctx, info)
	if err != nil {
		return indexadvisor.Result{}, err
	}
	res.Target = q.target
	return res, nil
}

// checkSeqScans asks the index advisor about every query.seq_scan finding
// and puts its answer in the advice. All of them together may take the
// lookup timeout; findings it does not get to keep their general advice.
func (q *Queries) checkSeqScans(ctx context.Context, rep *advisor.Report) {
	if q.indexes == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	rep.CheckSeqScans(func(queryid string) (advisor.IndexCheck, bool) {
		id, err := strconv.ParseInt(queryid, 10, 64)
		if err != nil || ctx.Err() != nil {
			return advisor.IndexCheck{}, false
		}
		res, err := q.SuggestIndex(ctx, id)
		if err != nil || res.Status == indexadvisor.NoCandidate {
			return advisor.IndexCheck{}, false
		}
		c := advisor.IndexCheck{Reason: res.Reason}
		if res.Index != nil {
			c.DDL = res.Index.DDL
		}
		return c, true
	})
}

// Summary returns the tracker's state without any queries.
func (q *Queries) Summary() collector.Snapshot { return q.tracker.Snapshot(0) }

// Top returns the n tracked queries with the most load, ranked like the
// metrics.
func (q *Queries) Top(n int) []collector.TrackedQuery { return q.tracker.TopQueries(n) }

// Report returns the snapshot report: the top queries and the advisors'
// findings. The sequential-scan advisor looks up a few plans, each within
// the lookup timeout.
//
// It also compares the last hour with the same hour a day earlier, or an
// hour earlier while the exporter holds less than a day, and reports the
// queries that got slower.
func (q *Queries) Report(ctx context.Context) advisor.Report {
	rep := advisor.Build(ctx, q.tracker.Snapshot(advisor.Scope), q, time.Now())
	rep.Target = q.target
	q.checkSeqScans(ctx, &rep)
	res, err := q.Compare(CompareParams{Options: q.regression})
	var notCovered collector.NotCoveredError
	if errors.As(err, &notCovered) {
		res, err = q.Compare(CompareParams{Offset: time.Hour, Options: q.regression})
	}
	if err == nil {
		rep.AddFindings(advisor.RegressionFindings(res))
	}
	return rep
}

// Get looks one queryid up in pg_stat_monitor. When pg_stat_monitor no
// longer retains it, or cannot be read, the answer comes from the cache of
// earlier lookups and cached is true. The error is ErrNotFound or
// ErrUnavailable.
func (q *Queries) Get(ctx context.Context, id int64) (info collector.QueryInfo, cached bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()

	info, found, err := q.lookup.QueryInfo(ctx, id)
	switch {
	case err != nil:
		q.logger.Error("query lookup failed", "queryid", id, "err", err)
		if info, found = q.cache.get(id); !found {
			return collector.QueryInfo{}, false, ErrUnavailable
		}
		return info, true, nil
	case found:
		q.cache.put(info)
		return info, false, nil
	default:
		if info, found = q.cache.get(id); !found {
			return collector.QueryInfo{}, false, ErrNotFound
		}
		return info, true, nil
	}
}

// Handler serves
//
//	GET /api/v1/queries            the tracked queries, most load first
//	GET /api/v1/queries/{queryid}  text, plan and users of one query
//	GET /api/v1/queries/{queryid}/index
//	                               an index that would help the query, by
//	                               the planner's estimate
//	GET /api/v1/report             snapshot report with advisor findings;
//	                               ?format=markdown for Markdown
//	GET /api/v1/compare            queries that got slower: the last hour
//	                               against a day earlier, or two releases;
//	                               ?format=markdown for Markdown
//	GET /api/v1/compare/values     the releases (--pgsm.compare-by values) held
type Handler struct {
	queries *Queries
	mux     *http.ServeMux
}

// New returns a Handler that answers from queries.
func New(queries *Queries) *Handler {
	h := &Handler{queries: queries, mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /api/v1/queries", h.list)
	h.mux.HandleFunc("GET /api/v1/queries/{queryid}", h.query)
	h.mux.HandleFunc("GET /api/v1/queries/{queryid}/index", h.suggestIndex)
	h.mux.HandleFunc("GET /api/v1/report", h.report)
	h.mux.HandleFunc("GET /api/v1/compare", h.compare)
	h.mux.HandleFunc("GET /api/v1/compare/values", h.compareValues)
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// QueryJSON is the JSON form of one query, used by the API and the MCP
// server. queryid is a string because JavaScript numbers lose precision
// above 2^53, and queryids are 64-bit.
type QueryJSON struct {
	QueryID      string    `json:"queryid" jsonschema:"pg_stat_monitor queryid, the same value as the queryid label of the metrics"`
	Query        string    `json:"query" jsonschema:"SQL text as pg_stat_monitor stores it; may contain literal values unless pgsm_normalized_query is on"`
	Command      string    `json:"command" jsonschema:"SELECT, INSERT, UPDATE, DELETE, ..."`
	Relations    []string  `json:"relations" jsonschema:"tables and views the query reads or writes"`
	Plan         string    `json:"plan,omitempty" jsonschema:"newest captured plan (EXPLAIN without costs); empty unless pgsm_enable_query_plan is on"`
	Databases    []string  `json:"databases"`
	Users        []string  `json:"users"`
	Applications []string  `json:"applications" jsonschema:"application_name values that ran the query"`
	LastSeen     time.Time `json:"last_seen" jsonschema:"start of the newest pg_stat_monitor bucket that has the query"`
	// Cached is true when pg_stat_monitor no longer retains the query and
	// the answer comes from an earlier lookup.
	Cached bool `json:"cached" jsonschema:"true when pg_stat_monitor no longer retains the query and this comes from an earlier lookup"`
}

// ToJSON converts info to its JSON form.
func ToJSON(info collector.QueryInfo, cached bool) QueryJSON {
	return QueryJSON{
		QueryID: strconv.FormatInt(info.QueryID, 10), Query: info.Query, Command: info.Command,
		Relations: nonNil(info.Relations), Plan: info.Plan, Databases: nonNil(info.Databases),
		Users: nonNil(info.Users), Applications: nonNil(info.Applications), LastSeen: info.LastSeen, Cached: cached,
	}
}

func (h *Handler) query(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("queryid"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "queryid must be a 64-bit integer")
		return
	}
	info, cached, err := h.queries.Get(r.Context(), id)
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeJSON(w, http.StatusOK, ToJSON(info, cached))
	}
}

func (h *Handler) suggestIndex(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("queryid"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "queryid must be a 64-bit integer")
		return
	}
	res, err := h.queries.SuggestIndex(r.Context(), id)
	var query indexadvisor.QueryError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, res)
	case errors.Is(err, ErrIndexAdvisorDisabled), errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.As(err, &query):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		writeError(w, http.StatusServiceUnavailable, err.Error())
	}
}

func (h *Handler) report(w http.ResponseWriter, r *http.Request) {
	rep := h.queries.Report(r.Context())
	switch f := r.URL.Query().Get("format"); f {
	case "", "json":
		writeJSON(w, http.StatusOK, rep)
	case "markdown", "md":
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, rep.Markdown())
	default:
		writeError(w, http.StatusBadRequest, "format must be json or markdown")
	}
}

func (h *Handler) compare(w http.ResponseWriter, r *http.Request) {
	p, err := ParseCompareParams(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	format := r.URL.Query().Get("format")
	if format != "" && format != "json" && format != "markdown" && format != "md" {
		writeError(w, http.StatusBadRequest, "format must be json or markdown")
		return
	}
	res, err := h.queries.Compare(p)
	if err != nil {
		writeError(w, CompareStatus(err), err.Error())
		return
	}
	if format == "markdown" || format == "md" {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, res.Markdown())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) compareValues(w http.ResponseWriter, _ *http.Request) {
	vals, err := h.queries.CompareValuesHeld()
	if err != nil {
		writeError(w, CompareStatus(err), err.Error())
		return
	}
	out := []compare.Value{}
	for _, v := range vals {
		out = append(out, compare.Value{Value: v.Value, FirstSeen: v.FirstSeen.UTC(), LastSeen: v.LastSeen.UTC()})
	}
	writeJSON(w, http.StatusOK, out)
}

// CompareStatus maps a Compare error to an HTTP status.
func CompareStatus(err error) int {
	var notCovered collector.NotCoveredError
	var bad BadRequestError
	switch {
	case errors.Is(err, collector.ErrCompareDisabled), errors.Is(err, collector.ErrCompareByUnset):
		return http.StatusNotFound
	case errors.Is(err, collector.ErrNoData):
		return http.StatusServiceUnavailable
	case errors.As(err, &notCovered), errors.As(err, &bad):
		return http.StatusUnprocessableEntity
	}
	// An unknown release, from CompareValues.
	return http.StatusUnprocessableEntity
}

// ParseCompareParams reads window, offset, before, after, datname,
// username, min_calls, factor, limit and all from a query string.
func ParseCompareParams(v url.Values) (CompareParams, error) {
	var p CompareParams
	var err error
	dur := func(name string) time.Duration {
		s := v.Get(name)
		if s == "" || err != nil {
			return 0
		}
		d, e := time.ParseDuration(s)
		if e != nil || d <= 0 || d%collector.SlotLength != 0 {
			err = fmt.Errorf("%s must be a positive multiple of %s, such as 1h or 24h", name, collector.SlotLength)
		}
		return d
	}
	p.Window, p.Offset = dur("window"), dur("offset")
	p.Before, p.After = v.Get("before"), v.Get("after")
	p.Datname, p.Username = v.Get("datname"), v.Get("username")
	if (p.Before == "") != (p.After == "") && err == nil {
		err = errors.New("give both before and after, or neither")
	}
	if s := v.Get("min_calls"); s != "" && err == nil {
		if p.MinCalls, err = strconv.ParseInt(s, 10, 64); err != nil || p.MinCalls < 1 {
			err = errors.New("min_calls must be a positive integer")
		}
	}
	if s := v.Get("factor"); s != "" && err == nil {
		if p.Factor, err = strconv.ParseFloat(s, 64); err != nil || p.Factor <= 1 || math.IsInf(p.Factor, 0) {
			err = errors.New("factor must be a number above 1")
		}
	}
	if s := v.Get("limit"); s != "" && err == nil {
		if p.Limit, err = strconv.Atoi(s); err != nil || p.Limit < 1 || p.Limit > 1000 {
			err = errors.New("limit must be between 1 and 1000")
		}
	}
	if s := v.Get("all"); s != "" && err == nil {
		if p.All, err = strconv.ParseBool(s); err != nil {
			err = errors.New("all must be true or false")
		}
	}
	return p, err
}

// trackedJSON is one entry of the list.
type trackedJSON struct {
	QueryID         string  `json:"queryid"`
	Datname         string  `json:"datname"`
	Username        string  `json:"username"`
	Calls           int64   `json:"calls"`
	ExecTimeSeconds float64 `json:"exec_time_seconds"`
	PlanChanges     int64   `json:"plan_changes"`
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	n := 50
	if s := r.URL.Query().Get("limit"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 1 || v > 1000 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 1000")
			return
		}
		n = v
	}
	out := []trackedJSON{}
	for _, q := range h.queries.Top(n) {
		out = append(out, trackedJSON{
			QueryID: strconv.FormatInt(q.QueryID, 10), Datname: q.Datname, Username: q.Username,
			Calls: q.Calls, ExecTimeSeconds: q.ExecTimeSeconds, PlanChanges: q.PlanChanges,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	// Query text and plans can hold literal values from the application.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// cache remembers the last max lookups, so a queryid pg_stat_monitor has
// dropped (after pgsm_max_buckets x pgsm_bucket_time, 10 minutes by
// default) can still be shown if someone looked at it before. Eviction
// is oldest insertion first.
type cache struct {
	mu    sync.Mutex
	max   int
	items map[int64]collector.QueryInfo
	order []int64
}

func newCache(size int) *cache {
	return &cache{max: size, items: map[int64]collector.QueryInfo{}}
}

func (c *cache) put(info collector.QueryInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.items[info.QueryID]; !ok {
		c.order = append(c.order, info.QueryID)
		if len(c.order) > c.max {
			delete(c.items, c.order[0])
			c.order = c.order[1:]
		}
	}
	c.items[info.QueryID] = info
}

func (c *cache) get(id int64) (collector.QueryInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	info, ok := c.items[id]
	return info, ok
}
