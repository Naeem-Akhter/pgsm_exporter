package collector

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// BenchmarkCollect measures one scrape's work in the exporter itself
// (not the SQL): adding a bucket's stats to the totals, ranking and
// building the metrics, for a growing number of tracked queries. Each
// iteration delivers one new bucket with every query in it, the worst
// case.
//
//	go test -run '^$' -bench Collect -benchmem ./internal/collector
func BenchmarkCollect(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("queries=%d", n), func(b *testing.B) {
			src := &benchSource{n: n}
			c := New(src, Config{TopN: 50, HistogramTopN: 20, ErrorsTopN: 20,
				IdleTimeout: time.Hour, ScrapeTimeout: time.Minute, RankHalfLife: 15 * time.Minute}, quietLogger)
			ch := make(chan prometheus.Metric, 4096)
			done := make(chan struct{})
			go func() {
				for range ch {
				}
				close(done)
			}()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				c.Collect(ch)
			}
			b.StopTimer()
			close(ch)
			<-done
		})
	}
}

// benchSource returns n queries in one new bucket per call.
type benchSource struct {
	fakeSource
	n      int
	bucket int
}

func (s *benchSource) PGSMVersion(ctx context.Context) (string, error) { return "2.4.1", nil }

func (s *benchSource) CompletedBuckets(_ context.Context, _ time.Time) ([]QueryStat, error) {
	s.bucket++
	stats := make([]QueryStat, s.n)
	for i := range stats {
		stats[i] = QueryStat{Datname: "app", Username: "app", QueryID: int64(i),
			LastBucket: at(s.bucket), Calls: 10, ExecTimeMillis: float64(i % 97),
			Resp: make([]int64, 3)}
	}
	return stats, nil
}
