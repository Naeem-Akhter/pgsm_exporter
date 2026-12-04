package collector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// SlotLength is the granularity of the comparison windows: the exporter
// keeps per-query sums for each slot of this length, on the database's
// clock, aligned to the hour.
const SlotLength = 5 * time.Minute

// WindowStat is one query's statistics summed over a window.
type WindowStat struct {
	Calls          int64
	ExecTimeMillis float64
	Rows           int64
	SharedBlksHit  int64
	SharedBlksRead int64
	// Resp counts calls per latency range, like QueryStat.Resp; nil when
	// part of the window had no histogram.
	Resp []int64

	seen   bool // something was added
	noHist bool // some of it had no histogram
}

func (w *WindowStat) add(s QueryStat) {
	w.Calls += s.Calls
	w.ExecTimeMillis += s.ExecTimeMillis
	w.Rows += s.Rows
	w.SharedBlksHit += s.SharedBlksHit
	w.SharedBlksRead += s.SharedBlksRead
	w.addResp(s.Resp, len(s.Resp) == 0)
}

func (w *WindowStat) merge(o *WindowStat) {
	w.Calls += o.Calls
	w.ExecTimeMillis += o.ExecTimeMillis
	w.Rows += o.Rows
	w.SharedBlksHit += o.SharedBlksHit
	w.SharedBlksRead += o.SharedBlksRead
	w.addResp(o.Resp, o.noHist || len(o.Resp) == 0)
}

// addResp adds a histogram range by range. When part of the window has
// no histogram, or histograms of different lengths (pg_stat_monitor's
// histogram settings changed), the window has no histogram at all, since
// a partial one would skew its percentiles.
func (w *WindowStat) addResp(resp []int64, missing bool) {
	switch {
	case w.noHist:
	case missing || (w.seen && len(w.Resp) != len(resp)):
		w.noHist, w.Resp = true, nil
	case !w.seen:
		w.Resp = slices.Clone(resp)
	default:
		for i, n := range resp {
			w.Resp[i] += n
		}
	}
	w.seen = true
}

// slot holds per-query sums for one SlotLength interval.
type slot struct {
	start   time.Time
	queries map[queryKey]*WindowStat
	trimmed bool // cut to history.perSlot queries once a newer slot began
}

// history keeps per-query sums per slot for a bounded time, so two
// windows (now and a day ago) can be compared. Memory is bounded by
// keep slots of at most perSlot queries each, plus the open slot.
type history struct {
	keep    int     // slots retained
	perSlot int     // queries kept in each closed slot, by execution time
	slots   []*slot // oldest first
}

func newHistory(retention time.Duration, perSlot int) *history {
	if retention <= 0 {
		return nil
	}
	return &history{keep: int((retention + SlotLength - 1) / SlotLength), perSlot: perSlot}
}

func (h *history) add(stats []QueryStat) {
	for _, s := range stats {
		sl := h.slotFor(s.LastBucket.Truncate(SlotLength))
		k := queryKey{s.Datname, s.Username, s.QueryID}
		w := sl.queries[k]
		if w == nil {
			w = &WindowStat{}
			sl.queries[k] = w
		}
		w.add(s)
	}
	h.prune()
}

// slotFor returns the slot that starts at start, creating it in order.
func (h *history) slotFor(start time.Time) *slot {
	i, found := slices.BinarySearchFunc(h.slots, start, func(s *slot, t time.Time) int { return s.start.Compare(t) })
	if found {
		return h.slots[i]
	}
	sl := &slot{start: start, queries: map[queryKey]*WindowStat{}}
	h.slots = slices.Insert(h.slots, i, sl)
	return sl
}

// prune drops slots older than the retention and trims closed slots to
// their perSlot busiest queries.
func (h *history) prune() {
	if len(h.slots) == 0 {
		return
	}
	newest := h.slots[len(h.slots)-1].start
	cutoff := newest.Add(-time.Duration(h.keep) * SlotLength)
	drop := 0
	for drop < len(h.slots) && !h.slots[drop].start.After(cutoff) {
		drop++
	}
	h.slots = slices.Delete(h.slots, 0, drop)
	for _, sl := range h.slots[:len(h.slots)-1] {
		if sl.trimmed {
			continue
		}
		sl.trimmed = true
		if len(sl.queries) <= h.perSlot {
			continue
		}
		type kv struct {
			k queryKey
			v *WindowStat
		}
		all := make([]kv, 0, len(sl.queries))
		for k, v := range sl.queries {
			all = append(all, kv{k, v})
		}
		slices.SortFunc(all, func(a, b kv) int { return cmp.Compare(b.v.ExecTimeMillis, a.v.ExecTimeMillis) })
		for _, e := range all[h.perSlot:] {
			delete(sl.queries, e.k)
		}
	}
}

// sum adds up every slot that starts in [from, to).
func (h *history) sum(from, to time.Time) map[queryKey]*WindowStat {
	out := map[queryKey]*WindowStat{}
	for _, sl := range h.slots {
		if sl.start.Before(from) || !sl.start.Before(to) {
			continue
		}
		for k, w := range sl.queries {
			o := out[k]
			if o == nil {
				o = &WindowStat{}
				out[k] = o
			}
			o.merge(w)
		}
	}
	return out
}

// GroupedQueryStat is a QueryStat for one value of the comparison key
// (an application name or an sqlcommenter value such as a release).
type GroupedQueryStat struct {
	QueryStat
	Value string
	// FirstBucket is the oldest bucket in which the value was seen; zero
	// means LastBucket.
	FirstBucket time.Time
}

// GroupSource reads per-query statistics split by the comparison key.
// PGSource implements it; a Source without it cannot compare releases.
type GroupSource interface {
	// CompletedQueryGroups returns per-query stats for each value of by,
	// summed over the completed buckets in (after, upTo], with
	// FirstBucket and LastBucket the oldest and newest buckets in which
	// the value was seen. Rows with no value are left out.
	CompletedQueryGroups(ctx context.Context, after, upTo time.Time, by GroupField) ([]GroupedQueryStat, error)
}

// valueState is what the exporter keeps for one value of the key.
type valueState struct {
	first, last time.Time
	queries     map[queryKey]*WindowStat
}

// groupHistory keeps per-query totals for the most recent values of the
// comparison key. They are never labels: a new release would otherwise
// add series forever.
type groupHistory struct {
	by     GroupField
	keep   int
	values map[string]*valueState
}

func (g *groupHistory) add(stats []GroupedQueryStat) {
	for _, s := range stats {
		if s.Value == "" {
			continue
		}
		first := s.FirstBucket
		if first.IsZero() {
			first = s.LastBucket
		}
		v := g.values[s.Value]
		if v == nil {
			v = &valueState{first: first, queries: map[queryKey]*WindowStat{}}
			g.values[s.Value] = v
		}
		if s.LastBucket.After(v.last) {
			v.last = s.LastBucket
		}
		if first.Before(v.first) {
			v.first = first
		}
		k := queryKey{s.Datname, s.Username, s.QueryID}
		w := v.queries[k]
		if w == nil {
			w = &WindowStat{}
			v.queries[k] = w
		}
		w.add(s.QueryStat)
	}
	// Forget the value seen least recently; ties go to the one first
	// seen earlier, then by name, so the result does not depend on map
	// order.
	for len(g.values) > g.keep {
		var oldest string
		for name, v := range g.values {
			if oldest == "" {
				oldest = name
				continue
			}
			o := g.values[oldest]
			if c := cmp.Or(v.last.Compare(o.last), v.first.Compare(o.first), cmp.Compare(name, oldest)); c < 0 {
				oldest = name
			}
		}
		delete(g.values, oldest)
	}
}

// ComparedValue is one value of the comparison key the exporter holds.
type ComparedValue struct {
	Value     string
	FirstSeen time.Time // start of the first bucket that had it
	LastSeen  time.Time // start of the newest bucket that had it
}

// ComparisonRow is one query in both windows of a comparison.
type ComparisonRow struct {
	Datname, Username string
	QueryID           int64
	Before, After     WindowStat
	// PlanBefore and PlanAfter summarize the most-used plan at the end of
	// each window; "" when unknown (no plan capture, or too long ago).
	PlanBefore, PlanAfter string
	// PlanChangedAt is when the plan used in After became the most used,
	// if that happened after the Before window ended; zero otherwise.
	PlanChangedAt time.Time
}

// Comparison is the result of CompareWindows or CompareValues.
type Comparison struct {
	// Windows mode: [BeforeFrom, BeforeTo) against [AfterFrom, AfterTo).
	BeforeFrom, BeforeTo, AfterFrom, AfterTo time.Time
	// Values mode: the two values of the key, and the key itself.
	By                      string
	BeforeValue, AfterValue string
	Values                  []ComparedValue // every value held, newest first
	Bounds                  []float64       // histogram upper bounds in seconds, as Resp
	Rows                    []ComparisonRow
	DataFrom                time.Time // oldest slot held (windows mode)
	PlanCapture             bool
}

// Comparison errors.
var (
	ErrCompareDisabled = errors.New("comparison is disabled (--pgsm.compare-retention=0)")
	ErrCompareByUnset  = errors.New("release comparison is disabled: set --pgsm.compare-by")
	ErrNoData          = errors.New("no completed pg_stat_monitor buckets read yet")
)

// NotCoveredError says a requested window starts before the data held.
type NotCoveredError struct{ Want, Have time.Time }

func (e NotCoveredError) Error() string {
	return fmt.Sprintf("the baseline window starts at %s, but the exporter holds data from %s only; "+
		"use a shorter offset, wait, or raise --pgsm.compare-retention",
		e.Want.UTC().Format(time.RFC3339), e.Have.UTC().Format(time.RFC3339))
}

// CompareWindows compares the last window of completed slots with the
// same window offset earlier. window and offset must be positive
// multiples of SlotLength.
func (c *Collector) CompareWindows(window, offset time.Duration) (Comparison, error) {
	if window <= 0 || offset <= 0 || window%SlotLength != 0 || offset%SlotLength != 0 {
		return Comparison{}, fmt.Errorf("window and offset must be positive multiples of %s", SlotLength)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.history
	if h == nil {
		return Comparison{}, ErrCompareDisabled
	}
	if len(h.slots) == 0 {
		return Comparison{}, ErrNoData
	}
	// Only complete slots: the newest is complete once its last bucket
	// has been read.
	newest := h.slots[len(h.slots)-1].start
	afterTo := newest
	if !c.totals.lastBucket.Add(c.settings.Duration).Before(newest.Add(SlotLength)) {
		afterTo = newest.Add(SlotLength)
	}
	cmpn := Comparison{
		AfterTo: afterTo, AfterFrom: afterTo.Add(-window),
		BeforeTo: afterTo.Add(-offset), BeforeFrom: afterTo.Add(-offset - window),
		DataFrom: h.slots[0].start, Bounds: c.bounds, PlanCapture: c.settings.PlanCapture,
	}
	if cmpn.BeforeFrom.Before(cmpn.DataFrom) {
		return Comparison{}, NotCoveredError{Want: cmpn.BeforeFrom, Have: cmpn.DataFrom}
	}
	before := h.sum(cmpn.BeforeFrom, cmpn.BeforeTo)
	after := h.sum(cmpn.AfterFrom, cmpn.AfterTo)
	// The newest bucket read inside each window marks its plan.
	cmpn.Rows = c.compareRows(before, after, cmpn.BeforeTo.Add(-c.settings.Duration), cmpn.AfterTo.Add(-c.settings.Duration))
	return cmpn, nil
}

// CompareValues compares the queries run under two values of the
// --pgsm.compare-by key, e.g. two releases.
func (c *Collector) CompareValues(beforeValue, afterValue string) (Comparison, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.groups == nil {
		return Comparison{}, ErrCompareByUnset
	}
	cmpn := Comparison{
		By: c.groups.by.Label, BeforeValue: beforeValue, AfterValue: afterValue,
		Bounds: c.bounds, PlanCapture: c.settings.PlanCapture, Values: c.valuesLocked(),
	}
	b, okB := c.groups.values[beforeValue]
	a, okA := c.groups.values[afterValue]
	if !okB || !okA {
		var known []string
		for _, v := range cmpn.Values {
			known = append(known, v.Value)
		}
		return cmpn, fmt.Errorf("%s %q or %q not seen recently; the exporter holds: %s",
			cmpn.By, beforeValue, afterValue, strings.Join(known, ", "))
	}
	cmpn.Rows = c.compareRows(b.queries, a.queries, b.last, a.last)
	return cmpn, nil
}

// CompareValuesHeld lists the values of the --pgsm.compare-by key the
// exporter holds, newest first.
func (c *Collector) CompareValuesHeld() ([]ComparedValue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.groups == nil {
		return nil, ErrCompareByUnset
	}
	return c.valuesLocked(), nil
}

func (c *Collector) valuesLocked() []ComparedValue {
	out := make([]ComparedValue, 0, len(c.groups.values))
	for name, v := range c.groups.values {
		out = append(out, ComparedValue{Value: name, FirstSeen: v.first, LastSeen: v.last})
	}
	slices.SortFunc(out, func(a, b ComparedValue) int {
		if c := b.LastSeen.Compare(a.LastSeen); c != 0 {
			return c
		}
		return cmp.Compare(a.Value, b.Value)
	})
	return out
}

// compareRows joins two windows' sums and adds what is known about plans as of
// beforeAt and afterAt. Callers hold c.mu.
func (c *Collector) compareRows(before, after map[queryKey]*WindowStat, beforeAt, afterAt time.Time) []ComparisonRow {
	keys := map[queryKey]bool{}
	for k := range before {
		keys[k] = true
	}
	for k := range after {
		keys[k] = true
	}
	out := make([]ComparisonRow, 0, len(keys))
	for k := range keys {
		r := ComparisonRow{Datname: k.datname, Username: k.username, QueryID: k.queryID}
		if w := before[k]; w != nil {
			r.Before = *w
			r.Before.Resp = slices.Clone(w.Resp)
		}
		if w := after[k]; w != nil {
			r.After = *w
			r.After.Resp = slices.Clone(w.Resp)
		}
		if p := c.totals.byPlan[k]; p != nil {
			sb, _, okB := p.shapeAt(beforeAt)
			sa, atA, okA := p.shapeAt(afterAt)
			if okB {
				r.PlanBefore = p.summaries[sb]
			}
			if okA {
				r.PlanAfter = p.summaries[sa]
			}
			if okB && okA && sb != sa && atA.After(beforeAt) {
				r.PlanChangedAt = atA
			}
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b ComparisonRow) int { return cmp.Compare(a.QueryID, b.QueryID) })
	return out
}
