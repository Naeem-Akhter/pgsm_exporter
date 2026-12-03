package collector

import (
	"hash/fnv"
	"regexp"
	"slices"
	"time"
)

// PlanStat counts how often one query ran with one plan in one bucket.
// Plan is pg_stat_monitor's query_plan text: the EXPLAIN output (without
// costs) of the plan the query actually used.
type PlanStat struct {
	Datname  string
	Username string
	QueryID  int64
	Bucket   time.Time
	Plan     string
	Calls    int64
}

// maxPlanShapes bounds the distinct plans remembered per query. Past it,
// new shapes still count as changes, but the distinct count stops growing.
const maxPlanShapes = 64

// planConstant matches the parts of a plan that vary with the query's
// parameter values rather than with the plan itself: quoted strings and
// numbers. pg_stat_monitor's planid hashes the plan text including them,
// so "Index Cond: (id = 42)" and "(id = 43)" get different planids. The
// \b anchors keep digits inside names such as "orders_2026_idx" intact.
var planConstant = regexp.MustCompile(`'(?:[^']|'')*'|\b\d+(?:\.\d+)?(?:[eE][+-]?\d+)?\b`)

// StripConstants replaces quoted strings and numbers in a plan or plan
// fragment with "?", so the text can be shown without the application's
// literal values.
func StripConstants(s string) string { return planConstant.ReplaceAllString(s, "?") }

// planShape returns a fingerprint of a plan that ignores constants, so
// two executions with the same plan but different parameter values get
// the same shape.
func planShape(plan string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(StripConstants(plan)))
	return h.Sum64()
}

// planState is what the exporter remembers about one query's plans.
type planState struct {
	current    uint64              // shape of the plan used most in the newest bucket
	shapes     map[uint64]struct{} // distinct shapes seen, up to maxPlanShapes
	changes    int64               // times the most-used plan differed from the bucket before
	lastBucket time.Time
}

// addPlans updates the plan state with newly completed buckets. For each
// query and bucket, the plan with the most calls is that bucket's plan; a
// change is counted when it differs from the previous bucket's. The first
// plan seen for a query is not a change.
func (t *totals) addPlans(stats []PlanStat) {
	type qb struct {
		queryKey
		bucket time.Time
	}
	type pick struct {
		shape uint64
		calls int64
	}
	// Calls per shape for each (query, bucket).
	perBucket := make(map[qb]map[uint64]int64)
	for _, s := range stats {
		k := qb{queryKey{s.Datname, s.Username, s.QueryID}, s.Bucket}
		if perBucket[k] == nil {
			perBucket[k] = make(map[uint64]int64)
		}
		perBucket[k][planShape(s.Plan)] += s.Calls
	}

	// Pick each bucket's plan, then apply buckets oldest first, so a
	// change is only ever measured against the bucket before it.
	keys := make([]qb, 0, len(perBucket))
	for k := range perBucket {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b qb) int { return a.bucket.Compare(b.bucket) })
	for _, k := range keys {
		var best pick
		for shape, calls := range perBucket[k] {
			// Ties go to the smaller shape, so the result does not depend
			// on Go's random map order.
			if calls > best.calls || (calls == best.calls && shape < best.shape) {
				best = pick{shape, calls}
			}
		}
		st, ok := t.byPlan[k.queryKey]
		if !ok {
			st = &planState{current: best.shape, shapes: map[uint64]struct{}{}}
			t.byPlan[k.queryKey] = st
		} else if best.shape != st.current {
			st.changes++
			st.current = best.shape
		}
		if len(st.shapes) < maxPlanShapes {
			st.shapes[best.shape] = struct{}{}
		}
		if k.bucket.After(st.lastBucket) {
			st.lastBucket = k.bucket
		}
	}
}
