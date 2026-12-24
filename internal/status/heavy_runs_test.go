package status

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/heavyslot"
)

func TestCollectorAttachesHeavyRuns(t *testing.T) {
	peak := uint64(512)
	c := NewCollector(CollectorConfig{HeavyRuns: func() *HeavyRunActivity {
		return &HeavyRunActivity{Slots: 1, Recent: []heavyslot.Run{
			{Class: heavyslot.ClassHeavy, Program: "fake-check", WaitMS: 1200, ExitCode: 2, PeakMemoryMB: &peak, PeakMemorySource: "rusage_maxrss"},
		}}
	}})
	st, err := c.Collect()
	if err != nil {
		t.Fatal(err)
	}
	if st.HeavyRuns == nil || len(st.HeavyRuns.Recent) != 1 || st.HeavyRuns.Recent[0].WaitMS != 1200 {
		t.Fatalf("heavy runs = %+v", st.HeavyRuns)
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"heavy_runs":{"slots":1`) || !strings.Contains(string(data), `"peak_memory_mb":512`) {
		t.Fatalf("heartbeat json missing heavy runs: %s", data)
	}

	st, err = NewCollector(CollectorConfig{}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if st.HeavyRuns != nil {
		t.Fatal("heavy runs reported without a provider")
	}
}
