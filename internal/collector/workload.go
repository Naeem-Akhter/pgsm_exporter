package collector

import (
	"cmp"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// WorkloadStat is the load from one application name and one set of SQL
// comments in one database, summed over completed buckets.
type WorkloadStat struct {
	Datname         string
	ApplicationName string
	Comments        string // pg_stat_monitor's comments column, e.g. "/*route='/orders'*/"
	LastBucket      time.Time
	Calls           int64
	ExecTimeMillis  float64
	Rows            int64
	// Resp counts executions per latency range, as QueryStat.Resp.
	Resp []int64
}

// GroupField is one dimension of the workload metrics: the application
// name, or one sqlcommenter key from the statement's comments.
type GroupField struct {
	Label      string // Prometheus label name
	CommentKey string // sqlcommenter key; "" means application_name
}

// otherGroup is the label value of the series that collects workload
// beyond Config.GroupLimit.
const otherGroup = "__other__"

// labelName is a valid Prometheus label name that is not reserved.
var labelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// ParseGroupBy parses the --pgsm.group-by flag: a comma-separated list of
// "application_name" and "comment.<key>" entries, where <key> is a
// sqlcommenter key such as route, controller or service.
func ParseGroupBy(spec string) ([]GroupField, error) {
	var fields []GroupField
	seen := map[string]bool{"datname": true} // datname is always a label
	for _, raw := range strings.Split(spec, ",") {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		f := GroupField{Label: item}
		if key, ok := strings.CutPrefix(item, "comment."); ok {
			switch {
			case !labelName.MatchString(key) || strings.HasPrefix(key, "__"):
				return nil, fmt.Errorf("--pgsm.group-by: %q: comment key must be a valid label name", item)
			case key == "traceparent" || key == "tracestate":
				// A new value per request: unbounded cardinality.
				return nil, fmt.Errorf("--pgsm.group-by: %q has a new value per request and cannot be a label", item)
			}
			f = GroupField{Label: key, CommentKey: key}
		} else if item != "application_name" {
			return nil, fmt.Errorf("--pgsm.group-by: unknown field %q (want application_name or comment.<key>)", item)
		}
		if seen[f.Label] {
			return nil, fmt.Errorf("--pgsm.group-by: label %q given twice", f.Label)
		}
		seen[f.Label] = true
		fields = append(fields, f)
	}
	return fields, nil
}

// commentPair matches one sqlcommenter key='value' pair. Values are
// URL-encoded and may escape a quote as \'.
var commentPair = regexp.MustCompile(`([A-Za-z0-9_.\-]+)\s*=\s*'((?:[^'\\]|\\.)*)'`)

// parseComments returns the sqlcommenter key/value pairs found in
// pg_stat_monitor's comments column. Later keys win over earlier ones.
func parseComments(s string) map[string]string {
	pairs := map[string]string{}
	for _, m := range commentPair.FindAllStringSubmatch(s, -1) {
		pairs[m[1]] = decodeCommentValue(m[2])
	}
	return pairs
}

// decodeCommentValue undoes sqlcommenter's escaping of a value: \' for a
// quote, then URL encoding.
func decodeCommentValue(v string) string {
	v = strings.ReplaceAll(v, `\'`, `'`)
	if dec, err := url.QueryUnescape(v); err == nil {
		v = dec
	}
	return v
}

// workloadKey identifies one workload series: the database plus the
// values of the group-by fields, in order, joined by a separator that
// cannot occur in a label value Prometheus accepts here.
type workloadKey struct {
	datname string
	values  string
}

const valueSep = "\x00"

// workloadTotals keeps running workload totals. A group admitted under
// the limit keeps its own series until it goes idle; once the limit is
// reached, new groups are added to the "other" series. Admission is
// first come, first served, so every series only goes up, as a counter
// must; re-ranking would move load in and out of "other".
type workloadTotals struct {
	fields []GroupField
	limit  int
	groups map[workloadKey]*WorkloadStat
	other  map[string]*WorkloadStat // per database
}

func newWorkloadTotals(fields []GroupField, limit int) *workloadTotals {
	return &workloadTotals{
		fields: fields,
		limit:  limit,
		groups: map[workloadKey]*WorkloadStat{},
		other:  map[string]*WorkloadStat{},
	}
}

// values returns s's group-by values, in the order of w.fields.
func (w *workloadTotals) values(s WorkloadStat) []string {
	var pairs map[string]string
	vals := make([]string, len(w.fields))
	for i, f := range w.fields {
		if f.CommentKey == "" {
			vals[i] = s.ApplicationName
			continue
		}
		if pairs == nil {
			pairs = parseComments(s.Comments)
		}
		vals[i] = pairs[f.CommentKey]
	}
	return vals
}

func (w *workloadTotals) add(stats []WorkloadStat) {
	for _, s := range stats {
		k := workloadKey{s.Datname, strings.Join(w.values(s), valueSep)}
		cur, ok := w.groups[k]
		if !ok {
			if len(w.groups) >= w.limit {
				cur = w.other[s.Datname]
				if cur == nil {
					cur = &WorkloadStat{Datname: s.Datname}
					w.other[s.Datname] = cur
				}
			} else {
				cur = &WorkloadStat{Datname: s.Datname}
				w.groups[k] = cur
			}
		}
		cur.Calls += s.Calls
		cur.ExecTimeMillis += s.ExecTimeMillis
		cur.Rows += s.Rows
		cur.Resp = addCounts(cur.Resp, s.Resp)
		if s.LastBucket.After(cur.LastBucket) {
			cur.LastBucket = s.LastBucket
		}
	}
}

// evictIdle forgets groups with no activity since cutoff, freeing their
// slots. "other" is kept: its counters must not reset.
func (w *workloadTotals) evictIdle(cutoff time.Time) {
	for k, g := range w.groups {
		if g.LastBucket.Before(cutoff) {
			delete(w.groups, k)
		}
	}
}

// workloadSeries is one exported workload series.
type workloadSeries struct {
	labels []string // datname, then the group-by values
	stat   WorkloadStat
}

// series returns every series in a stable order: groups, then "other".
func (w *workloadTotals) series() []workloadSeries {
	out := make([]workloadSeries, 0, len(w.groups)+len(w.other))
	for k, g := range w.groups {
		lv := append([]string{k.datname}, strings.Split(k.values, valueSep)...)
		out = append(out, workloadSeries{lv, *g})
	}
	for db, g := range w.other {
		lv := []string{db}
		for range w.fields {
			lv = append(lv, otherGroup)
		}
		out = append(out, workloadSeries{lv, *g})
	}
	slices.SortFunc(out, func(a, b workloadSeries) int {
		return cmp.Compare(strings.Join(a.labels, valueSep), strings.Join(b.labels, valueSep))
	})
	return out
}
