package status

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestMemoryCgroupsClassifiesLaneCapBeforeHostPressure(t *testing.T) {
	psi := 12.0
	observation := &memoryCgroupObservation{rootPressure: 25, rootPressureOK: true,
		rows: []memoryCgroupSample{{
			row:          MemoryCgroupRow{Name: "build.scope", Kind: "lane", CurrentMB: 990, PSISomeAvg10: &psi},
			currentBytes: 990_000_000, maxBytes: 1_000_000_000, pressureKnown: true,
			maxEvents: 4, oomKills: 2, eventsKnown: true,
		}},
	}
	sampler := newMemoryCgroupSampler(func() (*memoryCgroupObservation, error) { return observation, nil })
	sampler.now = func() time.Time { return time.Unix(100, 0) }
	first := sampler.collect(8)
	if first == nil || len(first.Top) != 1 || !first.Top[0].AtCap || len(first.Events) != 1 || first.Events[0].Kind != "lane_at_cap" {
		t.Fatalf("cap observation = %+v", first)
	}
	second := sampler.collect(8)
	if len(second.Events) != 1 {
		t.Fatalf("repeated cap created another event: %+v", second.Events)
	}
	observation.rows[0].oomKills = 3
	third := sampler.collect(8)
	if len(third.Events) != 2 || third.Events[1].Kind != "kernel_oom_kill" || third.Events[1].Value != 1 {
		t.Fatalf("kernel OOM delta = %+v", third.Events)
	}
	for _, event := range third.Events {
		if event.Kind == "host_pressure" {
			t.Fatal("host headroom was incorrectly classified as host pressure")
		}
	}
}

func TestMemoryCgroupsBoundsPayloadAndFailsOpen(t *testing.T) {
	observation := &memoryCgroupObservation{rootPressure: 30, rootPressureOK: true}
	for i := 0; i < 40; i++ {
		observation.rows = append(observation.rows, memoryCgroupSample{
			row:          MemoryCgroupRow{Name: fmt.Sprintf("lane-%02d.scope", i), Kind: "lane", CurrentMB: uint64(1000 + i)},
			currentBytes: uint64(1000+i) * 1_000_000,
		})
		observation.journal = append(observation.journal, memoryJournalKill{
			id: fmt.Sprintf("cursor-%d", i), name: fmt.Sprintf("lane-%02d.scope", i), cause: "systemd-oomd memory pressure",
		})
	}
	sampler := newMemoryCgroupSampler(func() (*memoryCgroupObservation, error) { return observation, nil })
	result := sampler.collect(1)
	data, err := json.Marshal(result)
	if err != nil || len(data) > memoryCgroupBlockLimit || len(result.Top) > 12 || len(result.Events) > 16 {
		t.Fatalf("unbounded report (%d bytes): %+v, %v", len(data), result, err)
	}
	if len(result.Top) == 0 || result.Top[0].Name != "lane-39.scope" {
		t.Fatalf("top contributor ordering = %+v", result.Top)
	}
	sampler.probe = func() (*memoryCgroupObservation, error) { return nil, errors.New("unreadable") }
	if got := sampler.collect(1); got != nil {
		t.Fatalf("unreadable source fabricated a report: %+v", got)
	}
	if got := newMemoryCgroupSampler(nil).collect(1); got != nil {
		t.Fatalf("disabled source fabricated a report: %+v", got)
	}
}
