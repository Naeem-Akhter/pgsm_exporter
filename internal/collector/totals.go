package collector

import (
	"cmp"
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

	// byPlan tracks plan changes; empty unless pg_stat_monitor captures
	// plans (pgsm_enable_query_plan).
	byPlan map[queryKey]*planState
}

// errorKey identifies one exported error series.
type errorKey struct {
	queryKey
	sqlCode string
}

func newTotals() *totals {
	return &totals{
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

// top returns copies of the n queries with the most total execution time.
func (t *totals) top(n int) []QueryStat {
	all := make([]QueryStat, 0, len(t.byQuery))
	for _, q := range t.byQuery {
		all = append(all, *q) // *q copies the struct
	}
	slices.SortFunc(all, func(a, b QueryStat) int {
		// Descending by exec time; queryid breaks ties so the order is
		// stable (Go randomizes map iteration order on purpose).
		if c := cmp.Compare(b.ExecTimeMillis, a.ExecTimeMillis); c != 0 {
			return c
		}
		return cmp.Compare(a.QueryID, b.QueryID)
	})
	if len(all) > n {
		all = all[:n]
	}
	return all
}

// addResp adds a latency histogram to q's, range by range. If the number
// of ranges changed (pg_stat_monitor's histogram settings changed with a
// restart), the old counts no longer line up, so they start over; for
// Prometheus that is an ordinary counter reset.
func addResp(q *QueryStat, resp []int64) {
	if len(resp) == 0 {
		return
	}
	if len(q.Resp) != len(resp) {
		q.Resp = make([]int64, len(resp))
	}
	for i, n := range resp {
		q.Resp[i] += n
	}
}
