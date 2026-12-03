// Package api serves a small read-only JSON API next to /metrics, so a
// dashboard can show the SQL behind a queryid label without putting
// query text in labels.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/advisor"
	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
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
}

// NewQueries returns a Queries. Each lookup may spend at most timeout in
// SQL.
func NewQueries(lookup Lookup, tracker Tracker, timeout time.Duration, logger *slog.Logger) *Queries {
	return &Queries{lookup: lookup, tracker: tracker, timeout: timeout, logger: logger, cache: newCache(1000)}
}

// Top returns the n tracked queries with the most load, ranked like the
// metrics.
func (q *Queries) Top(n int) []collector.TrackedQuery { return q.tracker.TopQueries(n) }

// Report returns the snapshot report: the top queries and the advisors'
// findings. The sequential-scan advisor looks up a few plans, each within
// the lookup timeout.
func (q *Queries) Report(ctx context.Context) advisor.Report {
	return advisor.Build(ctx, q.tracker.Snapshot(advisor.Scope), q, time.Now())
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
//	GET /api/v1/report             snapshot report with advisor findings;
//	                               ?format=markdown for Markdown
type Handler struct {
	queries *Queries
	mux     *http.ServeMux
}

// New returns a Handler that answers from queries.
func New(queries *Queries) *Handler {
	h := &Handler{queries: queries, mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /api/v1/queries", h.list)
	h.mux.HandleFunc("GET /api/v1/queries/{queryid}", h.query)
	h.mux.HandleFunc("GET /api/v1/report", h.report)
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
