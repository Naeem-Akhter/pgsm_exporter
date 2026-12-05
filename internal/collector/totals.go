package collector

import (
	"cmp"
	"math"
	"slices"
	"time"
)

// queryKey identifies one exported series. Two QueryStats with the same
// key are the same query and are added together.
type queryKey struct {
	datname, username string
	queryID           int64
}

// totals turns pg_stat_monitor's per-bucket stats into running totals,
// which only go up, as Prometheus counters require. It is not safe for
// concurrent use; the Collector guards it with a mutex.
type totals struct {
	byQuery    map[queryKey]*QueryStat
	lastBucket time.Time // newest bucket added so far

	byError map[errorKey]*ErrorStat
	// bySQLCode counts failures of all queries, so it survives the top-N
	// cut and idle eviction. SQLSTATEs are a fixed, small set.
	bySQLCode map[string]int64

	// halfLife sets how fast the ranking score forgets past load; 0 ranks
	// by total execution time since tracking started.
	halfLife time.Duration
	// scores rank queries for the top-N cut: execution time that decays
	// with halfLife, measured on bucket timestamps.
	scores map[queryKey]*score
	// exported holds the queries in the last exported top N. They keep
	// their place until a challenger's score beats theirs by keepMargin,
	// so series do not flap when two queries have similar load.
	exported map[queryKey]bool

	// byPlan tracks plan changes; empty unless pg_stat_monitor captures
	// plans (pgsm_enable_query_plan).
	byPlan map[queryKey]*planState
}

// errorKey identifies one exported error series.
type errorKey struct {
	queryKey
	sqlCode string
}

// keepMargin is the hysteresis of the top-N cut: a query already
// exported ranks as if its score were this much higher.
const keepMargin = 1.25

// score is a query's decayed execution time, valid at time at.
type score struct {
	value float64 // milliseconds
	at    time.Time
}

// decayed returns the score as of now.
func (s score) decayed(now time.Time, halfLife time.Duration) float64 {
	if halfLife <= 0 || !now.After(s.at) {
		return s.value
	}
	return s.value * math.Exp2(-float64(now.Sub(s.at))/float64(halfLife))
}

func newTotals() *totals {
	return &totals{
		scores:    make(map[queryKey]*score),
		exported:  make(map[queryKey]bool),
		byQuery:   make(map[queryKey]*QueryStat),
		byError:   make(map[errorKey]*ErrorStat),
		bySQLCode: make(map[string]int64),
		byPlan:    make(map[queryKey]*planState),
	}
}

// addErrors adds the error counts of newly completed buckets.
func (t *totals) addErrors(stats []ErrorStat) {
	for _, s := range stats {
		k := errorKey{queryKey{s.Datname, s.Username, s.QueryID}, s.SQLCode}
		cur, ok := t.byError[k]
		if !ok {
			cur = &ErrorStat{Datname: s.Datname, Username: s.Username, QueryID: s.QueryID, SQLCode: s.SQLCode}
			t.byError[k] = cur
		}
		cur.Count += s.Count
		if s.LastBucket.After(cur.LastBucket) {
			cur.LastBucket = s.LastBucket
		}
		t.bySQLCode[s.SQLCode] += s.Count
	}
}

// topErrors returns copies of the n error series with the most failures.
func (t *totals) topErrors(n int) []ErrorStat {
	all := make([]ErrorStat, 0, len(t.byError))
	for _, e := range t.byError {
		all = append(all, *e)
	}
	slices.SortFunc(all, func(a, b ErrorStat) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		if c := cmp.Compare(a.QueryID, b.QueryID); c != 0 {
			return c
		}
		return cmp.Compare(a.SQLCode, b.SQLCode)
	})
	if len(all) > n {
		all = all[:n]
	}
	return all
}

// add adds the stats of newly completed buckets to the running totals.
func (t *totals) add(stats []QueryStat) {
	for _, s := range stats {
		k := queryKey{s.Datname, s.Username, s.QueryID}
		cur, ok := t.byQuery[k]
		if !ok {
			cur = &QueryStat{Datname: s.Datname, Username: s.Username, QueryID: s.QueryID}
			t.byQuery[k] = cur
		}
		cur.Calls += s.Calls
		cur.ExecTimeMillis += s.ExecTimeMillis
		cur.Rows += s.Rows
		cur.SharedBlksHit += s.SharedBlksHit
		cur.SharedBlksRead += s.SharedBlksRead
		addResp(cur, s.Resp)
		sc := t.scores[k]
		if sc == nil {
			sc = &score{at: s.LastBucket}
			t.scores[k] = sc
		}
		sc.value = sc.decayed(s.LastBucket, t.halfLife) + s.ExecTimeMillis
		if s.LastBucket.After(sc.at) {
			sc.at = s.LastBucket
		}
		if s.LastBucket.After(cur.LastBucket) {
			cur.LastBucket = s.LastBucket
		}
		if s.LastBucket.After(t.lastBucket) {
			t.lastBucket = s.LastBucket
		}
	}
}

// evictIdle forgets queries with no activity for longer than idle, so
// memory stays bounded. Time is measured on the database's clock (bucket
// start times), so clock skew with the exporter host does not matter.
func (t *totals) evictIdle(idle time.Duration) {
	cutoff := t.lastBucket.Add(-idle)
	for k, q := range t.byQuery {
		if q.LastBucket.Before(cutoff) {
			delete(t.byQuery, k) // deleting during range is allowed in Go
			delete(t.scores, k)
			delete(t.exported, k)
		}
	}
	for k, e := range t.byError {
		if e.LastBucket.Before(cutoff) {
			delete(t.byError, k)
		}
	}
	for k, p := range t.byPlan {
		if p.lastBucket.Before(cutoff) {
			delete(t.byPlan, k)
		}
	}
}

// top returns copies of the n queries with the highest ranking score:
// recent execution time when halfLife is set, else total execution time.
// Queries exported last time rank as if their score were keepMargin
// higher. top does not change which queries count as exported; see
// markExported.
func (t *totals) top(n int) []QueryStat {
	type ranked struct {
		q     QueryStat
		score float64
	}
	all := make([]ranked, 0, len(t.byQuery))
	for k, q := range t.byQuery {
		sc := q.ExecTimeMillis
		if s, ok := t.scores[k]; ok && t.halfLife > 0 {
			sc = s.decayed(t.lastBucket, t.halfLife)
		}
		if t.exported[k] {
			sc *= keepMargin
		}
		all = append(all, ranked{*q, sc}) // *q copies the struct
	}
	slices.SortFunc(all, func(a, b ranked) int {
		// Descending by score; queryid breaks ties so the order is
		// stable (Go randomizes map iteration order on purpose).
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.q.QueryID, b.q.QueryID)
	})
	if len(all) > n {
		all = all[:n]
	}
	out := make([]QueryStat, len(all))
	for i, r := range all {
		out[i] = r.q
	}
	return out
}

// markExported records the queries just exported, for the hysteresis
// in top.
func (t *totals) markExported(qs []QueryStat) {
	clear(t.exported)
	for _, q := range qs {
		t.exported[queryKey{q.Datname, q.Username, q.QueryID}] = true
	}
}

// addResp adds a latency histogram to q's, range by range.
func addResp(q *QueryStat, resp []int64) {
	q.Resp = addCounts(q.Resp, resp)
}

// addCounts adds a latency histogram to sum, range by range, and returns
// the result. If the number of ranges changed (pg_stat_monitor's
// histogram settings changed with a restart), the old counts no longer
// line up, so they start over; for Prometheus that is an ordinary counter
// reset.
func addCounts(sum, resp []int64) []int64 {
	if len(resp) == 0 {
		return sum
	}
	if len(sum) != len(resp) {
		sum = make([]int64, len(resp))
	}
	for i, n := range resp {
		sum[i] += n
	}
	return sum
}

// newTotalsHalfLife returns totals that rank by decayed execution time.
func newTotalsHalfLife(halfLife time.Duration) *totals {
	t := newTotals()
	t.halfLife = halfLife
	return t
}
