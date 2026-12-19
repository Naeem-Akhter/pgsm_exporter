package collector

import "context"

// QueryText is the SQL of one query, as pg_stat_monitor stores it.
type QueryText struct {
	Datname string
	QueryID int64
	Query   string
}

const queryTextsSQL = `
SELECT DISTINCT ON (coalesce(datname, ''), queryid) coalesce(datname, ''), queryid, query
FROM pg_stat_monitor
WHERE queryid = ANY($1) AND query <> ''
ORDER BY coalesce(datname, ''), queryid, bucket_start_time DESC`

// QueryTexts returns the text of those queries that pg_stat_monitor
// still retains.
func (s PGSource) QueryTexts(ctx context.Context, queryIDs []int64) ([]QueryText, error) {
	rows, err := s.Pool.Query(ctx, queryTextsSQL, queryIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var texts []QueryText
	for rows.Next() {
		var t QueryText
		if err := rows.Scan(&t.Datname, &t.QueryID, &t.Query); err != nil {
			return nil, err
		}
		texts = append(texts, t)
	}
	return texts, rows.Err()
}

// Restore adds statistics from before this process started to the
// comparison history, from a store that outlived the last one. They must
// be older than every bucket this Collector has read, or they would count
// twice. Counters are not touched: a restart resets them, as Prometheus
// expects.
func (c *Collector) Restore(stats []QueryStat) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.history == nil {
		return
	}
	for _, s := range stats {
		// Rank the slot's queries again, now that it has more of them.
		c.history.slotFor(s.LastBucket.Truncate(SlotLength)).trimmed = false
	}
	c.history.add(stats)
}

// QueriesPerSlot is how many queries the comparison history keeps in each
// closed slot, and so how many are worth restoring.
func (cfg Config) QueriesPerSlot() int {
	// At least twice the exported top N, so a query near the cut is
	// still compared.
	return max(2*cfg.TopN, 100)
}

// onBuckets passes newly counted buckets on. Callers hold c.mu.
func (c *Collector) onBuckets(stats []QueryStat) {
	if c.cfg.OnBuckets != nil && len(stats) > 0 {
		c.cfg.OnBuckets(stats, c.bounds)
	}
}

// OnBucketsFunc receives completed buckets right after they were
// counted, one QueryStat per query and bucket, with the upper bounds of
// QueryStat.Resp. It runs in the middle of a scrape, so it must not wait,
// and it must not change its arguments.
type OnBucketsFunc func(stats []QueryStat, bounds []float64)
