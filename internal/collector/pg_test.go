package collector

import (
	"math"
	"slices"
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
