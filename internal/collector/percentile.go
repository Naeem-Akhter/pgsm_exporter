package collector

import "math"

// Percentile returns the upper bound, in seconds, of the histogram range
// that holds the p-th quantile of resp. open is true when that is the
// last, open-ended range: the value is then its lower bound. It returns 0
// for an empty or mismatched histogram.
func Percentile(resp []int64, bounds []float64, p float64) (sec float64, open bool) {
	if len(resp) == 0 || len(resp) != len(bounds) {
		return 0, false
	}
	var total int64
	for _, n := range resp {
		total += n
	}
	if total == 0 {
		return 0, false
	}
	want := int64(math.Ceil(p * float64(total)))
	var cum int64
	for i, n := range resp {
		cum += n
		if cum >= want {
			if math.IsInf(bounds[i], 1) {
				if i == 0 {
					return 0, false
				}
				return bounds[i-1], true
			}
			return bounds[i], false
		}
	}
	return 0, false
}
