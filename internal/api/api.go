// Package api serves a small read-only JSON API next to /metrics, so a
// dashboard can show the SQL behind a queryid label without putting
// query text in labels.
package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// Lookup finds one query in pg_stat_monitor; collector.PGSource
// implements it.
type Lookup interface {
	QueryInfo(ctx context.Context, queryID int64) (collector.QueryInfo, bool, error)
}

// Tracker lists the queries the exporter tracks; *collector.Collector
// implements it.
type Tracker interface {
	TopQueries(n int) []collector.TrackedQuery
}

// Handler serves
//
//	GET /api/v1/queries            the tracked queries, most load first
//	GET /api/v1/queries/{queryid}  text, plan and users of one query
type Handler struct {
	lookup  Lookup
	tracker Tracker
	timeout time.Duration
	logger  *slog.Logger
	cache   *cache
	mux     *http.ServeMux
}

// New returns a Handler. Each lookup may spend at most timeout in SQL.
func New(lookup Lookup, tracker Tracker, timeout time.Duration, logger *slog.Logger) *Handler {
	h := &Handler{lookup: lookup, tracker: tracker, timeout: timeout, logger: logger, cache: newCache(1000), mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /api/v1/queries", h.list)
	h.mux.HandleFunc("GET /api/v1/queries/{queryid}", h.query)
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

// queryJSON is the response for one query. queryid is a string because
// JavaScript numbers lose precision above 2^53, and queryids are 64-bit.
type queryJSON struct {
	QueryID      string    `json:"queryid"`
	Query        string    `json:"query"`
	Command      string    `json:"command"`
	Relations    []string  `json:"relations"`
	Plan         string    `json:"plan,omitempty"`
	Databases    []string  `json:"databases"`
	Users        []string  `json:"users"`
	Applications []string  `json:"applications"`
	LastSeen     time.Time `json:"last_seen"`
	// Cached is true when pg_stat_monitor no longer retains the query and
	// the answer comes from an earlier lookup.
	Cached bool `json:"cached"`
}

func (h *Handler) query(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("queryid"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "queryid must be a 64-bit integer")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	info, found, err := h.lookup.QueryInfo(ctx, id)
	cached := false
	switch {
	case err != nil:
		h.logger.Error("query lookup failed", "queryid", id, "err", err)
		if info, found = h.cache.get(id); !found {
			writeError(w, http.StatusServiceUnavailable, "cannot read pg_stat_monitor")
			return
		}
		cached = true
	case found:
		h.cache.put(info)
	default:
		if info, found = h.cache.get(id); !found {
			writeError(w, http.StatusNotFound,
				"queryid not in pg_stat_monitor's retained buckets (pgsm_max_buckets x pgsm_bucket_time) and not looked up before")
			return
		}
		cached = true
	}
	writeJSON(w, http.StatusOK, queryJSON{
		QueryID: strconv.FormatInt(info.QueryID, 10), Query: info.Query, Command: info.Command,
		Relations: nonNil(info.Relations), Plan: info.Plan, Databases: nonNil(info.Databases),
		Users: nonNil(info.Users), Applications: nonNil(info.Applications), LastSeen: info.LastSeen, Cached: cached,
	})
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
	for _, q := range h.tracker.TopQueries(n) {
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
