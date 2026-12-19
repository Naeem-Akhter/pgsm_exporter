// Package store keeps per-query history outside the exporter, for as
// long as the user wants. It is optional (--store.*) and never in the way
// of a scrape: the collector hands over the rows it has just read, and a
// background Writer sends them to a Backend, retrying while it is down.
package store

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// Batch is the completed buckets of one server read by one refresh.
type Batch struct {
	Target string
	Stats  []collector.QueryStat // one per query and bucket
	Bounds []float64             // upper bounds, in seconds, of QueryStat.Resp
	Texts  []collector.QueryText // empty unless query text is stored
}

// History selects what Load reads back.
type History struct {
	Target       string
	From, Before time.Time // bucket starts in [From, Before)
	PerSlot      int       // at most this many queries per slot, by execution time
	Bounds       []float64 // leave out histograms with other bounds
}

// Backend is one kind of database. Only the Writer's goroutine calls it.
type Backend interface {
	// Init creates the tables if they are missing.
	Init(ctx context.Context) error
	// Write stores a batch. After an error the Writer passes the same
	// batch again, of which some rows may be stored already; rows that are
	// already there are left alone.
	// It returns how many rows were new.
	Write(ctx context.Context, b Batch) (int64, error)
	// Load returns sums per query and collector.SlotLength, with
	// LastBucket set to the start of the slot.
	Load(ctx context.Context, h History) ([]collector.QueryStat, error)
	// Expire deletes what is older than before.
	Expire(ctx context.Context, before time.Time) error
	Close()
}

// PermanentError marks a batch that the Backend will never accept, so
// retrying it would only hold up the ones behind it.
type PermanentError struct{ Err error }

func (e PermanentError) Error() string { return e.Err.Error() }
func (e PermanentError) Unwrap() error { return e.Err }

// Config holds the Writer's tunables.
type Config struct {
	Retention time.Duration // 0 keeps history forever
	// MaxQueuedRows bounds the memory used while the store is slow or
	// down; beyond it the oldest batches are dropped.
	MaxQueuedRows int
}

// DefaultMaxQueuedRows is about an hour of 1500 active queries.
const DefaultMaxQueuedRows = 100_000

const (
	opTimeout   = 30 * time.Second
	slowTimeout = 2 * time.Minute // loading and expiring history
	expireEvery = time.Hour
	minBackoff  = time.Second
	maxBackoff  = time.Minute
	// maxKnownTexts bounds Target.known.
	maxKnownTexts = 100_000
)

// Values of the "operation" label on pgsm_exporter_store_errors_total.
const (
	opInit    = "init"
	opWrite   = "write"
	opTexts   = "query_text"
	opRestore = "restore"
	opExpire  = "expire"
)

// Target is one watched server, as the Writer sees it.
type Target struct {
	Name string
	// Texts reads the text of queries from the server; nil unless query
	// text is stored. It runs only for queries not stored recently.
	Texts func(ctx context.Context, queryIDs []int64) ([]collector.QueryText, error)
	// Restore receives the history from before this process started; nil
	// when there is nothing to restore it into.
	Restore        func([]collector.QueryStat)
	RestoreWindow  time.Duration
	RestorePerSlot int

	// first is the oldest bucket this process read itself. The store's
	// older ones complete the comparison history; newer ones would be
	// counted twice.
	first    time.Time
	restored bool
	known    map[textKey]bool // texts stored since the last expiry
	expiries int              // Writer.expiries when known was last emptied
}

type textKey struct {
	datname string
	queryID int64
}

type item struct {
	target *Target
	batch  Batch
}

// Writer sends batches to a Backend in the background.
type Writer struct {
	backend Backend
	cfg     Config
	logger  *slog.Logger
	backoff time.Duration // first retry delay; tests shorten it

	mu     sync.Mutex
	queue  []item
	queued int // rows waiting, including the batch being written

	wake    chan struct{} // capacity 1: something was queued
	closing chan struct{} // closed by Close: flush and return
	done    chan struct{} // closed when run has returned
	cancel  context.CancelFunc

	ready      bool // Init succeeded
	lastExpire time.Time
	expiries   int
	failing    bool // the last operation failed; log only the first

	rows, dropped prometheus.Counter
	errs          *prometheus.CounterVec
	lastWrite     prometheus.Gauge
	queuedDesc    *prometheus.Desc
}

// New returns a Writer. Start begins writing.
func New(b Backend, cfg Config, logger *slog.Logger) *Writer {
	if cfg.MaxQueuedRows <= 0 {
		cfg.MaxQueuedRows = DefaultMaxQueuedRows
	}
	w := &Writer{
		backend: b,
		cfg:     cfg,
		logger:  logger,
		backoff: minBackoff,
		wake:    make(chan struct{}, 1),
		closing: make(chan struct{}),
		done:    make(chan struct{}),
		rows: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "pgsm_exporter_store_rows_written_total",
			Help: "Rows (one per query and bucket) added to the history store.",
		}),
		dropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "pgsm_exporter_store_rows_dropped_total",
			Help: "Rows lost because the history store was down or slow for too long, or refused them.",
		}),
		errs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "pgsm_exporter_store_errors_total",
			Help: "Failed operations on the history store; writes are retried.",
		}, []string{"operation"}),
		lastWrite: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "pgsm_exporter_store_last_write_timestamp_seconds",
			Help: "When the history store last accepted a batch; 0 before the first one.",
		}),
		queuedDesc: prometheus.NewDesc("pgsm_exporter_store_queued_rows",
			"Rows waiting to be written to the history store.", nil, nil),
	}
	for _, op := range []string{opInit, opWrite, opTexts, opRestore, opExpire} {
		w.errs.WithLabelValues(op)
	}
	return w
}

// Describe implements prometheus.Collector.
func (w *Writer) Describe(ch chan<- *prometheus.Desc) {
	for _, c := range []prometheus.Collector{w.rows, w.dropped, w.errs, w.lastWrite} {
		c.Describe(ch)
	}
	ch <- w.queuedDesc
}

// Collect implements prometheus.Collector.
func (w *Writer) Collect(ch chan<- prometheus.Metric) {
	for _, c := range []prometheus.Collector{w.rows, w.dropped, w.errs, w.lastWrite} {
		c.Collect(ch)
	}
	w.mu.Lock()
	n := w.queued
	w.mu.Unlock()
	ch <- prometheus.MustNewConstMetric(w.queuedDesc, prometheus.GaugeValue, float64(n))
}

// Add queues the buckets of one refresh. It never waits, because the
// collector calls it in the middle of a scrape. The caller must not
// change stats or bounds afterwards.
func (w *Writer) Add(t *Target, stats []collector.QueryStat, bounds []float64) {
	if len(stats) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if t.first.IsZero() {
		t.first = stats[0].LastBucket
		for _, s := range stats {
			if s.LastBucket.Before(t.first) {
				t.first = s.LastBucket
			}
		}
	}
	w.queue = append(w.queue, item{t, Batch{Target: t.Name, Stats: stats, Bounds: bounds}})
	w.queued += len(stats)
	for w.queued > w.cfg.MaxQueuedRows && len(w.queue) > 1 {
		n := len(w.queue[0].batch.Stats)
		w.queue[0] = item{}
		w.queue = w.queue[1:]
		w.queued -= n
		w.dropped.Add(float64(n))
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Start writes in the background until Close.
func (w *Writer) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	go func() {
		defer close(w.done)
		w.run(ctx)
	}()
}

// Close writes what is queued, for as long as ctx allows, and stops.
func (w *Writer) Close(ctx context.Context) {
	close(w.closing)
	select {
	case <-w.done:
	case <-ctx.Done():
		w.cancel() // interrupts the running statement
		<-w.done
	}
	w.cancel()
	w.mu.Lock()
	lost := w.queued
	w.mu.Unlock()
	if lost > 0 {
		w.logger.Warn("stopped with rows not written to the history store", "rows", lost)
	}
	w.backend.Close()
}

func (w *Writer) run(ctx context.Context) {
	w.init(ctx) // early, so a wrong DSN or missing privilege is in the log
	for {
		for {
			it, ok := w.next()
			if !ok {
				break
			}
			if !w.deliver(ctx, it) {
				return
			}
			w.restore(ctx, it)
			w.expire(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-w.closing:
			if w.empty() {
				return
			}
		case <-w.wake:
		}
	}
}

func (w *Writer) empty() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.queue) == 0
}

func (w *Writer) next() (item, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.queue) == 0 {
		return item{}, false
	}
	it := w.queue[0]
	w.queue[0] = item{} // let the rows go once they are written
	w.queue = w.queue[1:]
	return it, true
}

// finished takes a batch's rows off the queue's count.
func (w *Writer) finished(n int) {
	w.mu.Lock()
	w.queued -= n
	w.mu.Unlock()
}

// fail counts an error and logs it, unless the store was already failing.
func (w *Writer) fail(op, msg string, err error) {
	w.errs.WithLabelValues(op).Inc()
	if !w.failing {
		w.logger.Error(msg, "operation", op, "err", err)
	}
	w.failing = true
}

func (w *Writer) init(ctx context.Context) bool {
	if w.ready {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	if err := w.backend.Init(ctx); err != nil {
		w.fail(opInit, "cannot set up the history store; retrying", err)
		return false
	}
	w.ready = true
	return true
}

// deliver writes one batch, retrying until it succeeds, the batch proves
// unacceptable, or the Writer is closed. It returns false in the last case.
func (w *Writer) deliver(ctx context.Context, it item) bool {
	rows := len(it.batch.Stats)
	it.batch.Texts = w.texts(ctx, it)
	for delay := w.backoff; ; delay = min(2*delay, maxBackoff) {
		if w.init(ctx) {
			err := w.write(ctx, it.batch)
			if err == nil {
				if w.failing {
					w.failing = false
					w.logger.Info("the history store works again")
				}
				for _, t := range it.batch.Texts {
					it.target.known[textKey{t.Datname, t.QueryID}] = true
				}
				w.finished(rows)
				return true
			}
			var permanent PermanentError
			if errors.As(err, &permanent) {
				w.errs.WithLabelValues(opWrite).Inc()
				w.logger.Error("the history store refused a batch; dropping it", "target", it.target.Name, "rows", rows, "err", err)
				w.dropped.Add(float64(rows))
				w.finished(rows)
				return true
			}
			w.fail(opWrite, "cannot write to the history store; retrying", err)
			w.ready = false // the database may have been replaced by an empty one
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-w.closing:
			// Shutting down: keep trying, but quickly, until Close's
			// deadline cancels ctx.
			timer.Stop()
			select {
			case <-time.After(min(delay, 250*time.Millisecond)):
			case <-ctx.Done():
				return false
			}
		}
	}
}

func (w *Writer) write(ctx context.Context, b Batch) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	n, err := w.backend.Write(ctx, b)
	if err != nil {
		return err
	}
	w.rows.Add(float64(n))
	w.lastWrite.SetToCurrentTime()
	return nil
}

// texts reads the text of the batch's queries that are not known to be
// stored. Without it the numbers are still worth storing, so an error is
// only counted; the queries stay unknown and are tried again.
func (w *Writer) texts(ctx context.Context, it item) []collector.QueryText {
	t := it.target
	if t.Texts == nil {
		return nil
	}
	// Send each text again after an expiry: that marks it as still in
	// use, and replaces it if it was deleted.
	if t.known == nil || t.expiries != w.expiries || len(t.known) > maxKnownTexts {
		t.known, t.expiries = map[textKey]bool{}, w.expiries
	}
	wanted := map[int64]bool{}
	for _, s := range it.batch.Stats {
		if !t.known[textKey{s.Datname, s.QueryID}] {
			wanted[s.QueryID] = true
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(wanted))
	for id := range wanted {
		ids = append(ids, id)
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	texts, err := t.Texts(ctx, ids)
	if err != nil {
		w.errs.WithLabelValues(opTexts).Inc()
		w.logger.Warn("cannot read query texts for the history store", "target", t.Name, "err", err)
		return nil
	}
	return texts
}

// restore loads the target's history from before this process started,
// once, after its first batch was written.
func (w *Writer) restore(ctx context.Context, it item) {
	t := it.target
	if t.Restore == nil || t.restored || !w.ready {
		return
	}
	w.mu.Lock()
	first := t.first
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, slowTimeout)
	defer cancel()
	stats, err := w.backend.Load(ctx, History{
		Target: t.Name, From: first.Add(-t.RestoreWindow).Truncate(collector.SlotLength), Before: first,
		PerSlot: t.RestorePerSlot, Bounds: it.batch.Bounds,
	})
	if err != nil {
		w.errs.WithLabelValues(opRestore).Inc()
		w.logger.Warn("cannot restore the comparison history; retrying with the next bucket", "target", t.Name, "err", err)
		return
	}
	t.restored = true
	if len(stats) > 0 {
		t.Restore(stats)
		w.logger.Info("restored the comparison history from the store", "target", t.Name, "before", first, "query_slots", len(stats))
	}
}

// expire deletes old history once an hour.
func (w *Writer) expire(ctx context.Context) {
	if w.cfg.Retention <= 0 || !w.ready || time.Since(w.lastExpire) < expireEvery {
		return
	}
	w.lastExpire = time.Now()
	w.expiries++
	ctx, cancel := context.WithTimeout(ctx, slowTimeout)
	defer cancel()
	if err := w.backend.Expire(ctx, time.Now().Add(-w.cfg.Retention)); err != nil {
		w.errs.WithLabelValues(opExpire).Inc()
		w.logger.Warn("cannot delete old history; retrying in an hour", "err", err)
	}
}
