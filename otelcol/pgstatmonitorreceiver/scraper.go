package pgstatmonitorreceiver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/collector/scraper/scrapererror"
	"go.uber.org/zap/exp/zapslog"

	"github.com/Naeem-Akhter/pgsm_exporter/internal/collector"
)

// scopeName identifies the receiver in the instrumentation scope, as
// Collector receivers do.
const scopeName = "github.com/Naeem-Akhter/pgsm_exporter/otelcol/pgstatmonitorreceiver"

// refresher is what the scraper needs from collector.Collector; tests
// substitute a fake source behind a real Collector.
type refresher interface {
	Refresh(ctx context.Context) collector.RefreshStatus
	Snapshot(n int) collector.Snapshot
}

type pgsmScraper struct {
	cfg     *Config
	set     receiver.Settings
	logger  *slog.Logger
	pool    *pgxpool.Pool
	coll    refresher
	host    string // server.address
	port    int64  // server.port
	started pcommon.Timestamp
	// newSource builds the collector's Source; tests replace it.
	newSource func(*pgxpool.Pool) collector.Source
}

func newScraper(cfg *Config, set receiver.Settings) *pgsmScraper {
	return &pgsmScraper{
		cfg:       cfg,
		set:       set,
		logger:    slog.New(zapslog.NewHandler(set.Logger.Core())),
		newSource: func(p *pgxpool.Pool) collector.Source { return collector.PGSource{Pool: p} },
	}
}

func (s *pgsmScraper) start(context.Context, component.Host) error {
	pc, err := pgxpool.ParseConfig(string(s.cfg.DSN))
	if err != nil {
		return errors.New("dsn is not a valid connection string")
	}
	pc.ConnConfig.RuntimeParams["application_name"] = "otelcol-pgstatmonitor"
	s.host, s.port = pc.ConnConfig.Host, int64(pc.ConnConfig.Port)
	// Lazy: the Collector starts even if PostgreSQL is down, and each
	// scrape reports the error until it is back.
	if s.pool, err = pgxpool.NewWithConfig(context.Background(), pc); err != nil {
		return err
	}
	timeout := s.cfg.Timeout
	if timeout <= 0 {
		timeout = s.cfg.CollectionInterval
	}
	s.coll = collector.New(s.newSource(s.pool), collector.Config{
		TopN:          s.cfg.TopN,
		HistogramTopN: s.cfg.HistogramTopN,
		IdleTimeout:   s.cfg.IdleTimeout,
		RankHalfLife:  s.cfg.RankHalfLife,
		ScrapeTimeout: timeout,
	}, s.logger)
	s.started = pcommon.NewTimestampFromTime(time.Now())
	return nil
}

func (s *pgsmScraper) shutdown(context.Context) error {
	if s.pool != nil {
		s.pool.Close()
	}
	return nil
}

func (s *pgsmScraper) scrape(ctx context.Context) (pmetric.Metrics, error) {
	st := s.coll.Refresh(ctx)
	switch {
	case !st.Checked:
		return pmetric.NewMetrics(), fmt.Errorf("cannot read pg_stat_monitor: %w", st.Err)
	case st.Version == "":
		return pmetric.NewMetrics(), errors.New("pg_stat_monitor is not installed in the connected database")
	}
	md := s.build(s.coll.Snapshot(s.cfg.TopN), pcommon.NewTimestampFromTime(time.Now()))
	if st.Err != nil {
		// The totals are unchanged but still valid: send them, and report
		// the failure. The next scrape reads the buckets this one missed.
		return md, scrapererror.NewPartialScrapeError(st.Err, 0)
	}
	return md, nil
}

// Attribute keys. db.namespace and db.response.status_code follow the
// OpenTelemetry database semantic conventions; the rest are specific to
// PostgreSQL.
const (
	attrDatabase = "db.namespace"
	attrUser     = "postgresql.user"
	attrQueryID  = "postgresql.query.id"
	attrSQLState = "db.response.status_code"
)

// build turns a snapshot into metrics. Counters are cumulative from the
// receiver's start: like pgsm_exporter, it adds each completed bucket
// once, so a value only drops when a query is evicted and comes back.
func (s *pgsmScraper) build(snap collector.Snapshot, now pcommon.Timestamp) pmetric.Metrics {
	md := pmetric.NewMetrics()
	rm := md.ResourceMetrics().AppendEmpty()
	res := rm.Resource().Attributes()
	res.PutStr("db.system.name", "postgresql")
	res.PutStr("server.address", s.host)
	res.PutInt("server.port", s.port)
	res.PutStr("pg_stat_monitor.version", snap.Version)

	sm := rm.ScopeMetrics().AppendEmpty()
	sm.Scope().SetName(scopeName)
	sm.Scope().SetVersion(s.set.BuildInfo.Version)
	ms := sm.Metrics()

	sum := func(name, desc, unit string) pmetric.NumberDataPointSlice {
		m := ms.AppendEmpty()
		m.SetName(name)
		m.SetDescription(desc)
		m.SetUnit(unit)
		sm := m.SetEmptySum()
		sm.SetIsMonotonic(true)
		sm.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
		return sm.DataPoints()
	}
	gauge := func(name, desc, unit string) pmetric.NumberDataPointSlice {
		m := ms.AppendEmpty()
		m.SetName(name)
		m.SetDescription(desc)
		m.SetUnit(unit)
		return m.SetEmptyGauge().DataPoints()
	}
	point := func(dps pmetric.NumberDataPointSlice) pmetric.NumberDataPoint {
		dp := dps.AppendEmpty()
		dp.SetStartTimestamp(s.started)
		dp.SetTimestamp(now)
		return dp
	}

	tracked := point(gauge("pg_stat_monitor.tracked_queries", "Queries the receiver holds totals for, before the top-N cut.", "{query}"))
	tracked.SetIntValue(int64(snap.Tracked))
	missed := point(sum("pg_stat_monitor.missed_buckets", "pg_stat_monitor buckets overwritten before they were read; their statistics are lost.", "{bucket}"))
	missed.SetIntValue(snap.MissedBuckets)

	errs := sum("postgresql.errors", "Failed executions of any query, by SQLSTATE.", "{execution}")
	for code, n := range snap.ErrorsBySQLCode {
		dp := point(errs)
		dp.SetIntValue(n)
		dp.Attributes().PutStr(attrSQLState, code)
	}

	calls := sum("postgresql.query.calls", "Executions of the query, failed ones included.", "{call}")
	execTime := sum("postgresql.query.exec_time", "Total execution time of the query.", "s")
	rows := sum("postgresql.query.rows", "Rows returned or affected by the query.", "{row}")
	hit := sum("postgresql.query.shared_blocks.hit", "Shared buffer hits of the query.", "{block}")
	read := sum("postgresql.query.shared_blocks.read", "Shared blocks the query read from disk or the OS cache.", "{block}")
	qerrs := sum("postgresql.query.errors", "Failed executions of the query, by SQLSTATE.", "{execution}")
	plans := sum("postgresql.query.plan_changes", "Times the plan the query used most in a bucket differed from the bucket before (constants ignored).", "{change}")

	dm := ms.AppendEmpty()
	dm.SetName("postgresql.query.duration")
	dm.SetDescription("Execution time per call, from pg_stat_monitor's latency histogram.")
	dm.SetUnit("s")
	hist := dm.SetEmptyHistogram()
	hist.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

	for i, q := range snap.Queries {
		label := func(a pcommon.Map) {
			a.PutStr(attrDatabase, q.Datname)
			a.PutStr(attrUser, q.Username)
			a.PutStr(attrQueryID, strconv.FormatInt(q.QueryID, 10))
		}
		for _, v := range []struct {
			dps     pmetric.NumberDataPointSlice
			i       int64
			f       float64
			isFloat bool
		}{
			{dps: calls, i: q.Calls},
			{dps: execTime, f: q.ExecTimeMillis / 1000, isFloat: true},
			{dps: rows, i: q.Rows},
			{dps: hit, i: q.SharedBlksHit},
			{dps: read, i: q.SharedBlksRead},
			{dps: plans, i: q.PlanChanges},
		} {
			dp := point(v.dps)
			if v.isFloat {
				dp.SetDoubleValue(v.f)
			} else {
				dp.SetIntValue(v.i)
			}
			label(dp.Attributes())
		}
		for code, n := range q.Errors {
			dp := point(qerrs)
			dp.SetIntValue(n)
			label(dp.Attributes())
			dp.Attributes().PutStr(attrSQLState, code)
		}

		if i >= s.cfg.HistogramTopN || len(q.Resp) == 0 || len(q.Resp) != len(snap.Bounds) {
			continue
		}
		hp := hist.DataPoints().AppendEmpty()
		hp.SetStartTimestamp(s.started)
		hp.SetTimestamp(now)
		label(hp.Attributes())
		// pg_stat_monitor's ranges are (lower, upper]: OTel explicit
		// bounds, with the open-ended last range as the overflow bucket.
		var count uint64
		for j, n := range q.Resp {
			count += uint64(n)
			hp.BucketCounts().Append(uint64(n))
			if !math.IsInf(snap.Bounds[j], 1) {
				hp.ExplicitBounds().Append(snap.Bounds[j])
			}
		}
		hp.SetCount(count)
		hp.SetSum(q.ExecTimeMillis / 1000)
	}
	return md
}
