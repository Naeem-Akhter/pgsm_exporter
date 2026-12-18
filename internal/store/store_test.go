package store

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeBackend records what it is given; errors are returned by successive
// calls, then nil.
type fakeBackend struct {
	mu        sync.Mutex
	initErrs  []error
	writeErrs []error
	loadErrs  []error
	block     chan struct{} // Write waits for it, when set
	inits     int
	batches   []Batch
	loads     []History
	history   []collector.QueryStat
	expired   []time.Time
	closed    bool
}

func pop(errs *[]error) error {
	if len(*errs) == 0 {
		return nil
	}
	err := (*errs)[0]
	*errs = (*errs)[1:]
	return err
}

func (f *fakeBackend) Init(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inits++
	return pop(&f.initErrs)
}

func (f *fakeBackend) Write(ctx context.Context, b Batch) (int64, error) {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := pop(&f.writeErrs); err != nil {
		return 0, err
	}
	f.batches = append(f.batches, b)
	return int64(len(b.Stats)), nil
}

func (f *fakeBackend) Load(_ context.Context, h History) ([]collector.QueryStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads = append(f.loads, h)
	return f.history, pop(&f.loadErrs)
}

func (f *fakeBackend) Expire(_ context.Context, before time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expired = append(f.expired, before)
	return nil
}

func (f *fakeBackend) Close() { f.closed = true }

func at(minute int) time.Time { return time.Date(2026, 12, 1, 12, minute, 0, 0, time.UTC) }

func stats(minute int, ids ...int64) []collector.QueryStat {
	var out []collector.QueryStat
	for _, id := range ids {
		out = append(out, collector.QueryStat{Datname: "app", Username: "u", QueryID: id, LastBucket: at(minute), Calls: 1})
	}
	return out
}

func newWriter(b Backend, cfg Config) *Writer {
	w := New(b, cfg, quiet)
	w.backoff = time.Millisecond
	return w
}

func closeSoon(t *testing.T, w *Writer, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	w.Close(ctx)
}

func expect(t *testing.T, w *Writer, want string) {
	t.Helper()
	var names []string
	for _, l := range strings.Split(strings.TrimSpace(want), "\n") {
		name, _, _ := strings.Cut(strings.TrimSpace(l), " ")
		name, _, _ = strings.Cut(name, "{")
		names = append(names, name)
	}
	got, err := testutil.CollectAndFormat(w, expfmt.TypeTextPlain, names...)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(strings.TrimSpace(want), "\n") {
		if !strings.Contains("\n"+string(got), "\n"+strings.TrimSpace(l)+"\n") {
			t.Errorf("missing %q in\n%s", strings.TrimSpace(l), got)
		}
	}
}

func TestWriterRetriesInOrder(t *testing.T) {
	down := errors.New("down")
	b := &fakeBackend{initErrs: []error{down, down}, writeErrs: []error{down}}
	w := newWriter(b, Config{})
	tg := &Target{Name: "orders"}
	w.Start()
	w.Add(tg, stats(1, 1, 2), nil)
	w.Add(tg, stats(2, 1), nil)
	w.Add(tg, nil, nil) // nothing new: not queued
	closeSoon(t, w, 10*time.Second)

	if len(b.batches) != 2 || b.batches[0].Stats[0].LastBucket != at(1) || b.batches[1].Stats[0].LastBucket != at(2) {
		t.Fatalf("batches = %+v", b.batches)
	}
	if b.batches[0].Target != "orders" || !b.closed {
		t.Errorf("target = %q, closed = %v", b.batches[0].Target, b.closed)
	}
	expect(t, w, `
		pgsm_exporter_store_rows_written_total 3
		pgsm_exporter_store_rows_dropped_total 0
		pgsm_exporter_store_queued_rows 0
		pgsm_exporter_store_errors_total{operation="init"} 2
		pgsm_exporter_store_errors_total{operation="write"} 1`)
}

// The collector calls Add during a scrape: a store that hangs must not
// hold it up, nor make memory grow without bound.
func TestAddNeverBlocks(t *testing.T) {
	b := &fakeBackend{block: make(chan struct{})}
	w := newWriter(b, Config{MaxQueuedRows: 4})
	tg := &Target{}
	w.Start()
	start := time.Now()
	for m := range 10 {
		w.Add(tg, stats(m, 1, 2), nil)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Add took %v with the store hanging", d)
	}
	w.mu.Lock()
	queued, newest := w.queued, w.queue[len(w.queue)-1].batch.Stats[0].LastBucket
	w.mu.Unlock()
	if queued > 4 || newest != at(9) {
		t.Errorf("queued %d rows, the newest from %v; want at most 4, keeping the newest", queued, newest)
	}
	// Close gives up at its deadline, even in the middle of a write.
	start = time.Now()
	closeSoon(t, w, 50*time.Millisecond)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Close took %v", d)
	}
	written, dropped := testutil.ToFloat64(w.rows), testutil.ToFloat64(w.dropped)
	if written != 0 || dropped != 20-float64(queued) {
		t.Errorf("written %v, dropped %v, queued %v of 20", written, dropped, queued)
	}
}

func TestRefusedBatchDoesNotBlockTheNext(t *testing.T) {
	b := &fakeBackend{writeErrs: []error{PermanentError{errors.New("bad data")}}}
	w := newWriter(b, Config{})
	w.Start()
	w.Add(&Target{}, stats(1, 1, 2), nil)
	w.Add(&Target{}, stats(2, 1), nil)
	closeSoon(t, w, 10*time.Second)
	if len(b.batches) != 1 || b.batches[0].Stats[0].LastBucket != at(2) {
		t.Errorf("batches = %+v", b.batches)
	}
	expect(t, w, `
		pgsm_exporter_store_rows_written_total 1
		pgsm_exporter_store_rows_dropped_total 2
		pgsm_exporter_store_queued_rows 0`)
}

func TestRestore(t *testing.T) {
	b := &fakeBackend{history: stats(0, 7), loadErrs: []error{errors.New("timeout")}}
	w := newWriter(b, Config{})
	var got [][]collector.QueryStat
	tg := &Target{Name: "orders", RestoreWindow: time.Hour, RestorePerSlot: 100,
		Restore: func(s []collector.QueryStat) { got = append(got, s) }}
	first := append(stats(12, 1), stats(11, 1)...)
	w.Add(tg, first, []float64{1, 2})
	w.Add(tg, stats(13, 1), []float64{1, 2})
	w.Add(tg, stats(14, 1), []float64{1, 2})
	w.Start()
	closeSoon(t, w, 10*time.Second)

	// The first attempt failed, so the second bucket tried again, with the
	// same limit: the oldest bucket this process read itself.
	if len(b.loads) != 2 || len(got) != 1 {
		t.Fatalf("%d loads, %d restores; want 2 and 1", len(b.loads), len(got))
	}
	h := b.loads[1]
	if h.Target != "orders" || !h.Before.Equal(at(11)) || !h.From.Equal(at(10).Add(-time.Hour)) || h.PerSlot != 100 || len(h.Bounds) != 2 {
		t.Errorf("history = %+v", h)
	}
}

func TestQueryTexts(t *testing.T) {
	b := &fakeBackend{}
	w := newWriter(b, Config{Retention: 24 * time.Hour})
	var asked [][]int64
	fail := true
	tg := &Target{Texts: func(_ context.Context, ids []int64) ([]collector.QueryText, error) {
		asked = append(asked, ids)
		if fail {
			fail = false
			return nil, errors.New("server down")
		}
		var out []collector.QueryText
		for _, id := range ids {
			out = append(out, collector.QueryText{Datname: "app", QueryID: id, Query: "SELECT 1"})
		}
		return out, nil
	}}
	w.lastExpire = time.Now()
	for m := range 3 {
		w.Add(tg, stats(m, 1), nil)
	}
	w.Start()
	closeSoon(t, w, 10*time.Second)
	// The failed read does not hold up the numbers; once stored, a text is
	// not read again.
	if len(asked) != 2 || len(b.batches) != 3 || len(b.batches[0].Texts) != 0 || len(b.batches[1].Texts) != 1 || len(b.batches[2].Texts) != 0 {
		t.Errorf("asked %v, batches %+v", asked, b.batches)
	}
}

func TestExpire(t *testing.T) {
	for _, tt := range []struct {
		retention time.Duration
		want      int
	}{{0, 0}, {24 * time.Hour, 1}} {
		b := &fakeBackend{}
		w := newWriter(b, Config{Retention: tt.retention})
		w.Start()
		w.Add(&Target{}, stats(1, 1), nil)
		w.Add(&Target{}, stats(2, 1), nil)
		closeSoon(t, w, 10*time.Second)
		if len(b.expired) != tt.want { // once an hour, not once per batch
			t.Errorf("retention %v: expired %d times, want %d", tt.retention, len(b.expired), tt.want)
		}
	}
}
