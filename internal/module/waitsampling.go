package module

import (
	"cmp"
	"context"
	"flag"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// The wait_sampling module turns pg_wait_sampling's profile into "where
// does the time go", per wait event and per query. pg_wait_sampling's
// background worker samples every process every profile_period
// (10 ms by default) and counts samples per process, wait event and
// query. samples × period is time, so rate() of the exported seconds is
// the average number of sessions in that state: the "average active
// sessions" view other databases call ASH.

// WaitSample is one row of pg_wait_sampling_profile: cumulative samples
// for one process, wait event and query since the last reset.
type WaitSample struct {
	PID       int32
	EventType string // "" with event "" means on CPU
	Event     string
	QueryID   int64 // 0 when the process ran no query
	Samples   int64
}

// WaitConfig is pg_wait_sampling's state in the connected database.
type WaitConfig struct {
	Loaded         bool          // in shared_preload_libraries
	Installed      bool          // CREATE EXTENSION done in this database
	ProfilePeriod  time.Duration // pg_wait_sampling.profile_period
	ProfileQueries string        // none, top or all
}

// WaitSource is the module's database boundary; tests use a fake.
type WaitSource interface {
	Config(ctx context.Context) (WaitConfig, error)
	Profile(ctx context.Context) ([]WaitSample, error)
}

var waitTopN = 20

func init() {
	Register(Entry{
		Name:        "wait_sampling",
		Description: "time spent per wait event and per query, from pg_wait_sampling's sampling profile",
		Flags: func(fs *flag.FlagSet) {
			fs.IntVar(&waitTopN, "collector.wait_sampling.top-n", waitTopN,
				"Queries to export per-query wait time for at most, ranked by sampled time")
		},
		New: func(d Deps) Module { return NewWaitSampling(PGWaitSampling{d.Pool}, waitTopN) },
	})
}

type rawKey struct {
	pid           int32
	eventType, ev string
	queryID       int64
}

type eventKey struct{ eventType, event string }

type queryWaitKey struct {
	queryID   int64
	eventType string
}

// WaitSampling is the wait_sampling module. pg_wait_sampling's counts
// reset when someone calls pg_wait_sampling_reset_profile() or a process
// entry is dropped, so the module keeps its own totals from the
// increase of each row since the previous scrape, as the core does with
// pg_stat_monitor's buckets.
type WaitSampling struct {
	src  WaitSource
	topN int

	prev    map[rawKey]int64 // samples per row at the previous scrape
	primed  bool             // prev holds a first read
	period  time.Duration
	byEvent map[eventKey]float64     // seconds
	byQuery map[queryWaitKey]float64 // seconds
	// lastSeen is when each query last had new samples; queries idle for
	// waitIdle are dropped, so memory stays bounded.
	lastSeen map[int64]time.Time
	now      func() time.Time

	eventSec *prometheus.Desc
	querySec *prometheus.Desc
	periodG  *prometheus.Desc
}

// NewWaitSampling returns the module; topN caps the queries exported.
func NewWaitSampling(src WaitSource, topN int) *WaitSampling {
	return &WaitSampling{
		src:      src,
		topN:     topN,
		prev:     map[rawKey]int64{},
		byEvent:  map[eventKey]float64{},
		byQuery:  map[queryWaitKey]float64{},
		lastSeen: map[int64]time.Time{},
		now:      time.Now,
		eventSec: prometheus.NewDesc("pg_wait_sampling_seconds_total",
			"Time processes spent per wait event, estimated as samples x profile period, since the exporter started. event_type and event are \"CPU\" when the process was running; idle waits (background processes' Activity, sessions waiting for the next statement) are left out.",
			[]string{"event_type", "event"}, nil),
		querySec: prometheus.NewDesc("pg_wait_sampling_query_seconds_total",
			"Time spent per query (pg_stat_monitor's queryid) and wait event type, estimated from samples, since the exporter started; the top --collector.wait_sampling.top-n queries.",
			[]string{"queryid", "event_type"}, nil),
		periodG: prometheus.NewDesc("pg_wait_sampling_profile_period_seconds",
			"pg_wait_sampling.profile_period: time one sample stands for.", nil, nil),
	}
}

// Detect needs the library preloaded (its settings only exist then) and
// the extension created in the connected database.
func (w *WaitSampling) Detect(ctx context.Context) (bool, string, error) {
	cfg, err := w.src.Config(ctx)
	switch {
	case err != nil:
		return false, "", err
	case !cfg.Loaded:
		return false, "pg_wait_sampling is not in shared_preload_libraries", nil
	case !cfg.Installed:
		return false, "extension pg_wait_sampling is not created in this database (CREATE EXTENSION pg_wait_sampling)", nil
	}
	w.period = cfg.ProfilePeriod
	return true, "", nil
}

// Describe sends the module's descriptors.
func (w *WaitSampling) Describe(ch chan<- *prometheus.Desc) {
	ch <- w.eventSec
	ch <- w.querySec
	ch <- w.periodG
}

// Collect reads the profile, adds each row's increase to the totals and
// sends them.
func (w *WaitSampling) Collect(ctx context.Context, ch chan<- prometheus.Metric) error {
	rows, err := w.src.Profile(ctx)
	if err != nil {
		return err
	}
	w.add(rows)

	ch <- prometheus.MustNewConstMetric(w.periodG, prometheus.GaugeValue, w.period.Seconds())
	for k, sec := range w.byEvent {
		ch <- prometheus.MustNewConstMetric(w.eventSec, prometheus.CounterValue, sec, k.eventType, k.event)
	}
	for _, q := range w.topQueries() {
		for k, sec := range w.byQuery {
			if k.queryID == q {
				ch <- prometheus.MustNewConstMetric(w.querySec, prometheus.CounterValue, sec, queryID(q), k.eventType)
			}
		}
	}
	return nil
}

// add turns cumulative rows into increases. The first read only primes
// prev: the profile may hold hours of samples from before the exporter
// started, which would show up as one huge spike. A row that went down
// was reset, so all of its current count is new.
func (w *WaitSampling) add(rows []WaitSample) {
	seen := make(map[rawKey]int64, len(rows))
	for _, r := range rows {
		if idleSample(r) {
			continue
		}
		k := rawKey{r.PID, r.EventType, r.Event, r.QueryID}
		seen[k] += r.Samples
	}
	if w.primed {
		for k, n := range seen {
			delta := n - w.prev[k]
			if delta < 0 {
				delta = n
			}
			if delta == 0 {
				continue
			}
			sec := float64(delta) * w.period.Seconds()
			et, ev := k.eventType, k.ev
			if et == "" && ev == "" {
				et, ev = "CPU", "CPU"
			}
			w.byEvent[eventKey{et, ev}] += sec
			if k.queryID != 0 {
				w.byQuery[queryWaitKey{k.queryID, et}] += sec
				w.lastSeen[k.queryID] = w.now()
			}
		}
	}
	w.prev, w.primed = seen, true

	cutoff := w.now().Add(-waitIdle)
	for id, t := range w.lastSeen {
		if t.Before(cutoff) {
			delete(w.lastSeen, id)
			for k := range w.byQuery {
				if k.queryID == id {
					delete(w.byQuery, k)
				}
			}
		}
	}
}

// idleSample reports samples of processes with nothing to do: background
// processes in their main loop (event_type Activity), the checkpointer
// sleeping on purpose to spread its writes (CheckpointWriteDelay), and
// client sessions waiting for the next statement (ClientRead outside any
// query). They would otherwise dominate the totals. ClientRead inside a
// query, as in COPY FROM STDIN, is kept.
func idleSample(r WaitSample) bool {
	return r.EventType == "Activity" ||
		r.Event == "CheckpointWriteDelay" ||
		(r.Event == "ClientRead" && r.QueryID == 0)
}

// waitIdle is how long a query's wait totals are kept without new samples.
const waitIdle = time.Hour

// topQueries returns the topN queries by total sampled time.
func (w *WaitSampling) topQueries() []int64 {
	total := map[int64]float64{}
	for k, sec := range w.byQuery {
		total[k.queryID] += sec
	}
	ids := make([]int64, 0, len(total))
	for id := range total {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b int64) int {
		if c := cmp.Compare(total[b], total[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	return ids[:min(len(ids), w.topN)]
}

// PGWaitSampling implements WaitSource with pgx.
type PGWaitSampling struct{ Pool *pgxpool.Pool }

// waitConfigSQL: the pg_wait_sampling.* settings exist only when the
// library is preloaded.
const waitConfigSQL = `
SELECT count(*) > 0,
       EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_wait_sampling'),
       coalesce(max(setting::int) FILTER (WHERE name = 'pg_wait_sampling.profile_period'), 10),
       coalesce(max(setting) FILTER (WHERE name = 'pg_wait_sampling.profile_queries'), '')
FROM pg_settings
WHERE name LIKE 'pg_wait_sampling.%'`

// Config runs waitConfigSQL.
func (p PGWaitSampling) Config(ctx context.Context) (WaitConfig, error) {
	var c WaitConfig
	var ms int
	err := p.Pool.QueryRow(ctx, waitConfigSQL).Scan(&c.Loaded, &c.Installed, &ms, &c.ProfileQueries)
	c.ProfilePeriod = time.Duration(ms) * time.Millisecond
	return c, err
}

// Profile reads pg_wait_sampling_profile; count is a bigint in recent
// versions and text in some older ones, hence the cast.
func (p PGWaitSampling) Profile(ctx context.Context) ([]WaitSample, error) {
	rows, err := p.Pool.Query(ctx, `
SELECT pid, coalesce(event_type, ''), coalesce(event, ''), coalesce(queryid, 0), count::bigint
FROM pg_wait_sampling_profile`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WaitSample
	for rows.Next() {
		var s WaitSample
		if err := rows.Scan(&s.PID, &s.EventType, &s.Event, &s.QueryID, &s.Samples); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
