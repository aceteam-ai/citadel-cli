package status

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestHostMemoryProcFixturesAndHeartbeat(t *testing.T) {
	fixtures := map[string]string{
		"/proc/loadavg":         "3.25 2.0 1.0 1/100 1\n",
		"/proc/meminfo":         "MemTotal: 2097152 kB\nSwapTotal: 1048576 kB\nSwapFree: 262144 kB\n",
		"/proc/vmstat":          "pgpgin 9\npswpin 100\npswpout 200\n",
		"/proc/stat":            "cpu 100 0 100 800 50 0 0 0 0 0\ncpu0 1 2 3 4 5 6 7 8\n",
		"/proc/pressure/memory": "some avg10=12.5 avg60=30 avg300=8 total=10\nfull avg10=2.5 avg60=4 avg300=1 total=2\n",
	}
	var paths []string
	now := time.Unix(1000, 0)
	p := hostMemoryProbes{
		read: func(path string) ([]byte, error) {
			paths = append(paths, path)
			value, ok := fixtures[path]
			if !ok {
				t.Fatalf("unexpected proc path %q", path)
			}
			return []byte(value), nil
		},
		now: func() time.Time { return now }, pageSize: 4096,
	}
	capacity := func() SystemMetrics {
		return collectCapacityMetrics(procCapacityProbes(func(path string) ([]byte, error) {
			paths = append(paths, path)
			if path == "/proc/loadavg" {
				return []byte(fixtures[path]), nil
			}
			return nil, errors.New("pressure source unavailable")
		}, func() int { return 4 }))
	}
	var sampler hostMemorySampler
	first := capacity()
	collectHostMemoryMetrics(&first, &sampler, p)
	if first.SwapUsedGB == nil || *first.SwapUsedGB != 0.75 || first.SwapTotalGB == nil || *first.SwapTotalGB != 1 ||
		first.PSIMemorySomeAvg10 == nil || *first.PSIMemorySomeAvg10 != 12.5 ||
		first.PSIMemoryFullAvg10 == nil || *first.PSIMemoryFullAvg10 != 2.5 ||
		first.Load1Backend == nil || *first.Load1Backend != 3.25 {
		t.Fatalf("wrong host memory fields: %+v", first)
	}
	if first.SwapInKBps != nil || first.SwapOutKBps != nil || first.CPUIOWaitPercent != nil || first.CPUPercentInterval != nil {
		t.Fatal("first counter sample fabricated a zero rate")
	}
	if !reflect.DeepEqual(paths, []string{"/proc/loadavg", "/proc/pressure/cpu", "/proc/pressure/io", "/proc/pressure/memory", "/proc/meminfo", "/proc/pressure/memory", "/proc/vmstat", "/proc/stat"}) {
		t.Fatalf("unexpected source paths: %v", paths)
	}

	now = now.Add(10 * time.Second)
	fixtures["/proc/vmstat"] = "pswpin 125\npswpout 250\n"
	fixtures["/proc/stat"] = "cpu 120 0 120 850 60 0 0 0 0 0\n"
	second := capacity()
	collectHostMemoryMetrics(&second, &sampler, p)
	if second.SwapInKBps == nil || *second.SwapInKBps != 10 ||
		second.SwapOutKBps == nil || *second.SwapOutKBps != 20 ||
		second.CPUIOWaitPercent == nil || *second.CPUIOWaitPercent != 10 {
		t.Fatalf("wrong rate units or deltas: %+v", second)
	}
	raw, err := json.Marshal(NodeStatus{System: second})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		System map[string]float64 `json:"system"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]float64{
		"load_1": 3.25, "swap_used_gb": 0.75, "swap_total_gb": 1,
		"swap_in_kbps": 10, "swap_out_kbps": 20, "cpu_iowait_percent": 10,
		"psi_mem_some_avg10": 12.5, "psi_mem_full_avg10": 2.5,
	} {
		if got, ok := wire.System[key]; !ok || got != want {
			t.Errorf("heartbeat field %s = %v, present=%t, want %v", key, got, ok, want)
		}
	}
}

func TestHostMemoryMissingAndMalformedSourcesStayAbsent(t *testing.T) {
	var sampler hostMemorySampler
	fixture := map[string][]byte{
		"/proc/meminfo":         []byte("SwapTotal: 100 kB\nSwapFree: 101 kB\n"),
		"/proc/pressure/memory": []byte("some avg10=NaN\nfull avg10=101\n"),
		"/proc/vmstat":          []byte("pswpin 1\npswpin 2\npswpout 3\n"),
		"/proc/stat":            []byte("cpu 1 2 3\n"),
	}
	p := hostMemoryProbes{
		read: func(path string) ([]byte, error) { return fixture[path], nil },
		now:  time.Now, pageSize: 4096,
	}
	var out SystemMetrics
	collectHostMemoryMetrics(&out, &sampler, p)
	if out.SwapUsedGB != nil || out.SwapTotalGB != nil || out.PSIMemorySomeAvg10 != nil ||
		out.PSIMemoryFullAvg10 != nil || out.SwapInKBps != nil || out.CPUIOWaitPercent != nil || out.CPUPercentInterval != nil {
		t.Fatalf("malformed source fabricated a measurement: %+v", out)
	}
	p.read = func(string) ([]byte, error) { return nil, errors.New("fixture unavailable") }
	collectHostMemoryMetrics(&out, &sampler, p)
	if out.SwapUsedGB != nil || out.SwapInKBps != nil || out.CPUIOWaitPercent != nil {
		t.Fatal("missing source fabricated a measurement")
	}
	if _, ok := parseHostCPUIOWait([]byte("cpu 1 2 3 4 5 6 7 8\n")); !ok {
		t.Fatal("valid aggregate cpu row rejected")
	}
	if _, ok := parseHostSwapPages([]byte("pswpin 1\npswpout 2\n")); !ok {
		t.Fatal("valid swap counters rejected")
	}
	if some, full := parseHostMemoryPSI([]byte("some avg10=-1\nfull avg10=+Inf\n")); some != nil || full != nil {
		t.Fatal("invalid pressure percentages accepted")
	}
	var unsupported SystemMetrics
	collectHostMemoryMetrics(&unsupported, &hostMemorySampler{}, hostMemoryProbes{})
	raw, err := json.Marshal(unsupported)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"swap_used_gb", "swap_total_gb", "swap_in_kbps", "swap_out_kbps", "cpu_iowait_percent", "cpu_percent_interval", "psi_cpu_some_avg10", "psi_mem_some_avg10", "psi_mem_full_avg10", "load_1"} {
		if json.Valid(raw) && containsJSONKey(raw, key) {
			t.Errorf("unsupported source emitted %s", key)
		}
	}
}

func containsJSONKey(raw []byte, key string) bool {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	_, ok := fields[key]
	return ok
}
