package collector

import (
	"context"
	"time"
)

// RunRefresh calls Refresh every interval until ctx is done, so completed
// buckets are read even when nobody scrapes: pg_stat_monitor overwrites a
// bucket pgsm_max_buckets × pgsm_bucket_time after it starts, and a gap in
// scrapes longer than that would lose it. Scrapes still refresh too; both
// are serialized by c.mu and each completed bucket is added once, so
// refreshing more often changes when data arrives, never how much.
func (c *Collector) RunRefresh(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rctx, cancel := context.WithTimeout(ctx, c.cfg.ScrapeTimeout)
			c.Refresh(rctx)
			cancel()
		}
	}
}
