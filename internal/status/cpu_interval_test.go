package status

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"
	"time"
)

// procStatProbes serves a fixed /proc/stat that the test swaps between
// collections. Every other proc source is absent.
type procStatProbes struct {
	stat string
	now  time.Time
}

func (f *procStatProbes) probes() hostMemoryProbes {
	return hostMemoryProbes{
		read: func(path string) ([]byte, error) {
			if path == "/proc/stat" {
				return []byte(f.stat), nil
			}
			return nil, errCapacityUnavailable
		},
		now:      func() time.Time { return f.now },
		pageSize: 4096,
	}
}

func (f *procStatProbes) collect(state *hostMemorySampler) SystemMetrics {
	var out SystemMetrics
	collectHostMemoryMetrics(&out, state, f.probes())
	return out
}

func approxPercent(got *float64, want float64) bool {
	return got != nil && math.Abs(*got-want) < 1e-9
}

func TestIntervalCPUPercentFromProcStatDeltas(t *testing.T) {
	// Fields: user nice system idle iowait irq softirq steal guest guest_nice.
	f := &procStatProbes{
		stat: "cpu 100 0 100 800 50 0 0 0 0 0\ncpu0 50 0 50 400 25 0 0 0 0 0\n",
		now:  time.Unix(1000, 0),
	}
	var state hostMemorySampler
	if first := f.collect(&state); first.CPUPercentInterval != nil {
		t.Fatal("first collection with no earlier sample fabricated an interval share")
	}

	// 30 s later: total +400, idle +150, iowait +50, so busy is 200/400.
	// Steal counts as busy, like the instantaneous figure.
	f.now = f.now.Add(30 * time.Second)
	f.stat = "cpu 200 0 150 950 100 0 0 50 0 0\n"
	second := f.collect(&state)
	if !approxPercent(second.CPUPercentInterval, 50) {
		t.Fatalf("cpu_percent_interval = %v, want 50", second.CPUPercentInterval)
	}
	if !approxPercent(second.CPUIOWaitPercent, 12.5) {
		t.Fatalf("iowait share changed: %v", second.CPUIOWaitPercent)
	}
	raw, err := json.Marshal(NodeStatus{System: second})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		System map[string]any `json:"system"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if got, ok := wire.System["cpu_percent_interval"].(float64); !ok || got != 50 {
		t.Fatalf("heartbeat cpu_percent_interval = %v", wire.System["cpu_percent_interval"])
	}
	if _, ok := wire.System["cpu_percent"]; !ok {
		t.Fatal("instantaneous cpu_percent dropped")
	}

	// Fully idle window reads a real zero, not absent.
	f.now = f.now.Add(30 * time.Second)
	f.stat = "cpu 200 0 150 1350 100 0 0 50 0 0\n"
	if idle := f.collect(&state); !approxPercent(idle.CPUPercentInterval, 0) {
		t.Fatalf("idle window = %v, want 0", idle.CPUPercentInterval)
	}
}

func TestIntervalCPUPercentIgnoresExtraCollectionBeforeHeartbeat(t *testing.T) {
	f := &procStatProbes{stat: "cpu 0 0 0 1000 0 0 0 0\n", now: time.Unix(1000, 0)}
	var state hostMemorySampler
	f.collect(&state) // heartbeat at t=0

	// A local status request at t=29.5: the host was idle until now.
	f.now = f.now.Add(29500 * time.Millisecond)
	f.stat = "cpu 0 0 0 3950 0 0 0 0\n"
	f.collect(&state)

	// Heartbeat at t=30: a burst used every CPU for the last half second.
	// The share must cover the full 30 s window, not the 0.5 s since the
	// status request.
	f.now = f.now.Add(500 * time.Millisecond)
	f.stat = "cpu 50 0 0 3950 0 0 0 0\n"
	hb := f.collect(&state)
	want := 100 * 50.0 / 3000.0
	if !approxPercent(hb.CPUPercentInterval, want) {
		t.Fatalf("cpu_percent_interval = %v, want %v over the full window", hb.CPUPercentInterval, want)
	}
}

func TestIntervalCPUPercentWindowBounds(t *testing.T) {
	f := &procStatProbes{stat: "cpu 0 0 0 1000 0 0 0 0\n", now: time.Unix(1000, 0)}
	var state hostMemorySampler
	f.collect(&state)

	f.now = f.now.Add(10 * time.Second)
	f.stat = "cpu 100 0 0 1900 0 0 0 0\n"
	if short := f.collect(&state); short.CPUPercentInterval != nil {
		t.Fatal("window shorter than the minimum produced a share")
	}

	// Silent for longer than the maximum window: every earlier sample is
	// stale, so the share is unknown rather than a multi-minute average.
	f.now = f.now.Add(cpuIntervalMaxWindow + time.Second)
	f.stat = "cpu 200 0 0 2800 0 0 0 0\n"
	if stale := f.collect(&state); stale.CPUPercentInterval != nil {
		t.Fatal("stale sample produced a share")
	}

	// Counters going backwards (for example a restored snapshot) omit the
	// field instead of wrapping around.
	f.now = f.now.Add(30 * time.Second)
	f.stat = "cpu 10 0 0 100 0 0 0 0\n"
	if back := f.collect(&state); back.CPUPercentInterval != nil {
		t.Fatal("backwards counters produced a share")
	}

	// Clock moving back drops future samples and stays absent.
	f.now = f.now.Add(-10 * time.Minute)
	f.stat = "cpu 20 0 0 200 0 0 0 0\n"
	if skew := f.collect(&state); skew.CPUPercentInterval != nil {
		t.Fatal("clock skew produced a share")
	}
}

func TestIntervalCPUPercentHistoryIsBounded(t *testing.T) {
	f := &procStatProbes{now: time.Unix(1000, 0)}
	var state hostMemorySampler
	for i := 0; i < 600; i++ {
		f.stat = "cpu " + strconv.Itoa(i*10) + " 0 0 " + strconv.Itoa(i*30) + " 0 0 0 0\n"
		out := f.collect(&state)
		if i >= 30 && !approxPercent(out.CPUPercentInterval, 25) {
			t.Fatalf("collection %d: cpu_percent_interval = %v, want 25", i, out.CPUPercentInterval)
		}
		f.now = f.now.Add(time.Second)
	}
	if len(state.cpuHistory) > cpuIntervalMaxKept {
		t.Fatalf("history grew to %d samples", len(state.cpuHistory))
	}
}
