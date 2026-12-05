package collector

import (
	"math"
	"slices"
	"strconv"
	"testing"
)

func TestParseHistogramRanges(t *testing.T) {
	// As printed by range() with pg_stat_monitor 2.4.1's defaults, cut short.
	got, err := parseHistogramRanges([]string{
		"{{0.000 - 1.000}", " (1.000 - 2.778}", " (57.234 - 101.000}", " (100000.000 - ...}}",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []float64{0.001, 0.002778, 0.101, math.Inf(1)}
	if !slices.Equal(got, want) {
		t.Errorf("bounds = %v, want %v", got, want)
	}

	// The le label is the shortest decimal for the bound, so SLO rules
	// can match it exactly; dividing 2.445 by 1000 would give
	// 0.0024449999999999997.
	got, err = parseHistogramRanges([]string{"{{0.000 - 2.445}", " (2.445 - 48.861}", " (48.861 - ...}}"})
	if err != nil {
		t.Fatal(err)
	}
	for i, le := range []string{"0.002445", "0.048861"} {
		if s := strconv.FormatFloat(got[i], 'g', -1, 64); s != le {
			t.Errorf("bound %d formats as %s, want %s", i, s, le)
		}
	}

	for _, bad := range [][]string{
		{"nonsense"},
		{"{{0.000 - ...}", " (1.000 - 2.000}}"},   // open range not last
		{"{{0.000 - 2.000}", " (2.000 - 1.000}}"}, // not increasing
	} {
		if _, err := parseHistogramRanges(bad); err == nil {
			t.Errorf("parseHistogramRanges(%q) succeeded, want an error", bad)
		}
	}
}
