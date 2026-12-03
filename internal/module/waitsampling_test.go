package module

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeWait struct {
	cfg      WaitConfig
	profiles [][]WaitSample // one per Profile call; the last repeats
}

func (f *fakeWait) Config(context.Context) (WaitConfig, error) { return f.cfg, nil }
func (f *fakeWait) Profile(context.Context) ([]WaitSample, error) {
	p := f.profiles[0]
	if len(f.profiles) > 1 {
		f.profiles = f.profiles[1:]
	}
	return p, nil
}

func TestWaitSamplingDetect(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  WaitConfig
		ok   bool
	}{
		{"not preloaded", WaitConfig{Installed: true}, false},
		{"not created", WaitConfig{Loaded: true}, false},
		{"ready", WaitConfig{Loaded: true, Installed: true, ProfilePeriod: 10 * time.Millisecond}, true},
	} {
		ok, reason, err := NewWaitSampling(&fakeWait{cfg: tt.cfg}, 1).Detect(context.Background())
		if err != nil || ok != tt.ok || (!ok && reason == "") {
			t.Errorf("%s: ok %v, reason %q, err %v; want ok %v", tt.name, ok, reason, err, tt.ok)
		}
	}
}

// TestWaitSampling scrapes three times: the first read only primes, the
// second adds increases (skipping background idle waits), and the third
// sees query 7's row reset, so its whole new count is added.
func TestWaitSampling(t *testing.T) {
	src := &fakeWait{
		cfg: WaitConfig{Loaded: true, Installed: true, ProfilePeriod: 10 * time.Millisecond},
		profiles: [][]WaitSample{
			{
				{PID: 1, EventType: "Timeout", Event: "PgSleep", QueryID: 7, Samples: 1000}, // history before start
				{PID: 9, EventType: "Activity", Event: "WalWriterMain", Samples: 500},
			},
			{
				{PID: 1, EventType: "Timeout", Event: "PgSleep", QueryID: 7, Samples: 1100},
				{PID: 2, QueryID: 8, Samples: 50}, // on CPU
				{PID: 2, EventType: "IO", Event: "DataFileRead", QueryID: 8, Samples: 20},
				{PID: 9, EventType: "Activity", Event: "WalWriterMain", Samples: 900},
				{PID: 3, EventType: "Client", Event: "ClientRead", Samples: 800},            // idle session
				{PID: 5, EventType: "Timeout", Event: "CheckpointWriteDelay", Samples: 300}, // checkpointer pacing
				{PID: 4, EventType: "Client", Event: "ClientRead", QueryID: 9, Samples: 5},  // COPY FROM STDIN
			},
			{
				{PID: 1, EventType: "Timeout", Event: "PgSleep", QueryID: 7, Samples: 30}, // reset
				{PID: 2, QueryID: 8, Samples: 50},
				{PID: 2, EventType: "IO", Event: "DataFileRead", QueryID: 8, Samples: 20},
			},
		},
	}
	w := NewWaitSampling(src, 1)
	if _, _, err := w.Detect(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := collectModule{w}
	testutil.CollectAndCount(c)
	testutil.CollectAndCount(c)

	want := `
# HELP pg_wait_sampling_query_seconds_total Time spent per query (pg_stat_monitor's queryid) and wait event type, estimated from samples, since the exporter started; the top --collector.wait_sampling.top-n queries.
# TYPE pg_wait_sampling_query_seconds_total counter
pg_wait_sampling_query_seconds_total{event_type="Timeout",queryid="7"} 1.3
# HELP pg_wait_sampling_seconds_total Time processes spent per wait event, estimated as samples x profile period, since the exporter started. event_type and event are "CPU" when the process was running; idle waits (background processes' Activity, sessions waiting for the next statement) are left out.
# TYPE pg_wait_sampling_seconds_total counter
pg_wait_sampling_seconds_total{event="CPU",event_type="CPU"} 0.5
pg_wait_sampling_seconds_total{event="ClientRead",event_type="Client"} 0.05
pg_wait_sampling_seconds_total{event="DataFileRead",event_type="IO"} 0.2
pg_wait_sampling_seconds_total{event="PgSleep",event_type="Timeout"} 1.3
# HELP pg_wait_sampling_profile_period_seconds pg_wait_sampling.profile_period: time one sample stands for.
# TYPE pg_wait_sampling_profile_period_seconds gauge
pg_wait_sampling_profile_period_seconds 0.01
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

func TestWaitSamplingEvictsIdleQueries(t *testing.T) {
	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	w := NewWaitSampling(nil, 10)
	w.period = 10 * time.Millisecond
	w.now = func() time.Time { return now }
	w.add([]WaitSample{{PID: 1, QueryID: 7, Samples: 1}})
	w.add([]WaitSample{{PID: 1, QueryID: 7, Samples: 2}})
	if len(w.byQuery) != 1 {
		t.Fatalf("byQuery = %v, want query 7", w.byQuery)
	}
	now = now.Add(2 * time.Hour)
	w.add([]WaitSample{{PID: 1, QueryID: 7, Samples: 2}}) // no new samples
	if len(w.byQuery) != 0 || len(w.lastSeen) != 0 {
		t.Errorf("after 2h idle: byQuery %v, lastSeen %v; want empty", w.byQuery, w.lastSeen)
	}
}
