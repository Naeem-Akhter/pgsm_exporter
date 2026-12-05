package api

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// comparingTracker is a Tracker that can compare. It records the
// windows asked for and answers with cmp, or err.
type comparingTracker struct {
	fakeTracker
	cmp            collector.Comparison
	err            error
	window, offset []time.Duration
	values         []string
}

func (c *comparingTracker) CompareWindows(window, offset time.Duration) (collector.Comparison, error) {
	c.window, c.offset = append(c.window, window), append(c.offset, offset)
	if c.err != nil {
		return collector.Comparison{}, c.err
	}
	return c.cmp, nil
}

func (c *comparingTracker) CompareValues(before, after string) (collector.Comparison, error) {
	c.values = append(c.values, before, after)
	cmp := c.cmp
	cmp.By, cmp.BeforeValue, cmp.AfterValue = "release", before, after
	return cmp, c.err
}

func (c *comparingTracker) CompareValuesHeld() ([]collector.ComparedValue, error) {
	return []collector.ComparedValue{{Value: "v2", FirstSeen: time.Unix(60, 0).UTC(), LastSeen: time.Unix(120, 0).UTC()}}, c.err
}

func slowerQuery() collector.Comparison {
	resp := func(calls int64, rng int) []int64 {
		r := make([]int64, 3)
		r[rng] = calls
		return r
	}
	return collector.Comparison{
		Bounds: []float64{0.001, 0.1, math.Inf(1)}, PlanCapture: true,
		Rows: []collector.ComparisonRow{{QueryID: 42, Datname: "app", Username: "bob",
			Before: collector.WindowStat{Calls: 100, ExecTimeMillis: 50, Resp: resp(100, 0)},
			After:  collector.WindowStat{Calls: 100, ExecTimeMillis: 5000, Resp: resp(100, 1)}}},
	}
}

func TestCompare(t *testing.T) {
	tr := &comparingTracker{cmp: slowerQuery()}
	h := New(NewQueries(&fakeLookup{}, tr, time.Second, quiet))

	code, body := get(t, h, "/api/v1/compare")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	if tr.window[0] != time.Hour || tr.offset[0] != 24*time.Hour {
		t.Errorf("defaults: window %v offset %v", tr.window[0], tr.offset[0])
	}
	var res struct {
		Mode    string
		Queries []struct {
			QueryID string `json:"queryid"`
			Status  string
			Ratio   float64
		}
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}
	if res.Mode != "windows" || len(res.Queries) != 1 || res.Queries[0].QueryID != "42" || res.Queries[0].Status != "regressed" || res.Queries[0].Ratio != 100 {
		t.Errorf("result = %s", body)
	}

	if code, _ := get(t, h, "/api/v1/compare?window=30m&offset=1h&factor=3&min_calls=10&limit=5&all=true"); code != http.StatusOK ||
		tr.window[1] != 30*time.Minute || tr.offset[1] != time.Hour {
		t.Errorf("status %d, window %v offset %v", code, tr.window[1], tr.offset[1])
	}

	if code, body := get(t, h, "/api/v1/compare?before=v1&after=v2"); code != http.StatusOK || !strings.Contains(body, `"mode":"values"`) ||
		strings.Join(tr.values, ",") != "v1,v2" {
		t.Errorf("values mode: %d %s (asked %v)", code, body, tr.values)
	}
	if code, body := get(t, h, "/api/v1/compare/values"); code != http.StatusOK ||
		body != `[{"value":"v2","first_seen":"1970-01-01T00:01:00Z","last_seen":"1970-01-01T00:02:00Z"}]` {
		t.Errorf("values: %d %s", code, body)
	}
}

func TestCompareErrors(t *testing.T) {
	tests := []struct {
		name    string
		tracker Tracker
		path    string
		code    int
		msg     string
	}{
		{"not a comparer", fakeTracker{}, "/api/v1/compare", http.StatusNotFound, "disabled"},
		{"disabled", &comparingTracker{err: collector.ErrCompareDisabled}, "/api/v1/compare", http.StatusNotFound, "disabled"},
		{"no data", &comparingTracker{err: collector.ErrNoData}, "/api/v1/compare", http.StatusServiceUnavailable, "no completed"},
		{"not covered", &comparingTracker{err: collector.NotCoveredError{Want: time.Unix(0, 0), Have: time.Unix(3600, 0)}},
			"/api/v1/compare", http.StatusUnprocessableEntity, "holds data from 1970-01-01T01:00:00Z"},
		{"bad window", &comparingTracker{}, "/api/v1/compare?window=7m", http.StatusBadRequest, "multiple of 5m0s"},
		{"bad factor", &comparingTracker{}, "/api/v1/compare?factor=1", http.StatusBadRequest, "above 1"},
		{"bad limit", &comparingTracker{}, "/api/v1/compare?limit=0", http.StatusBadRequest, "limit"},
		{"before only", &comparingTracker{}, "/api/v1/compare?before=v1", http.StatusBadRequest, "both before and after"},
		{"values unset", &comparingTracker{err: collector.ErrCompareByUnset}, "/api/v1/compare/values", http.StatusNotFound, "--pgsm.compare-by"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, body := get(t, New(NewQueries(&fakeLookup{}, tt.tracker, time.Second, quiet)), tt.path)
			if code != tt.code || !strings.Contains(body, tt.msg) {
				t.Errorf("%d %s; want %d containing %q", code, body, tt.code, tt.msg)
			}
		})
	}
}

// TestReportRegressions checks the report adds query.regression
// findings, and falls back to an hour's offset while a day is not held.
func TestReportRegressions(t *testing.T) {
	tr := &comparingTracker{cmp: slowerQuery()}
	rep := NewQueries(&fakeLookup{}, tr, time.Second, quiet).Report(t.Context())
	if len(rep.Findings) == 0 || rep.Findings[0].Advisor != "query.regression" || rep.Findings[0].QueryID != "42" {
		t.Errorf("findings = %+v", rep.Findings)
	}

	nc := &comparingTracker{err: collector.NotCoveredError{}}
	NewQueries(&fakeLookup{}, nc, time.Second, quiet).Report(t.Context())
	if len(nc.offset) != 2 || nc.offset[0] != 24*time.Hour || nc.offset[1] != time.Hour {
		t.Errorf("offsets tried = %v", nc.offset)
	}
}
