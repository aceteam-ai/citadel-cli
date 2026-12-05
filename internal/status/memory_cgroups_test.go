package status

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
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

func TestMemoryCgroupsHostPressureNamesTopAnonGrowth(t *testing.T) {
	now := time.Unix(100, 0)
	observation := &memoryCgroupObservation{rootPressure: 25, rootPressureOK: true,
		rows: []memoryCgroupSample{
			{row: MemoryCgroupRow{Name: "build.scope", Kind: "lane", CurrentMB: 400}, key: "lanes.slice/build.scope", anonBytes: 100_000_000, anonKnown: true},
			{row: MemoryCgroupRow{Name: "chat.scope", Kind: "lane", CurrentMB: 300}, key: "lanes.slice/chat.scope", anonBytes: 200_000_000, anonKnown: true},
		},
	}
	sampler := newMemoryCgroupSampler(func() (*memoryCgroupObservation, error) { return observation, nil })
	sampler.now = func() time.Time { return now }
	if got := sampler.collect(1); got == nil || len(got.Events) != 0 {
		t.Fatalf("pressure must be sustained: %+v", got)
	}
	observation.rows[0].anonBytes += 80_000_000
	observation.rows[1].anonBytes += 10_000_000
	now = now.Add(30 * time.Second)
	sampler.collect(1)
	observation.rows[0].anonBytes += 80_000_000
	observation.rows[1].anonBytes += 10_000_000
	now = now.Add(31 * time.Second)
	got := sampler.collect(1)
	if got == nil || len(got.Events) != 1 || got.Events[0].Kind != "host_pressure" ||
		got.Events[0].Name != "build.scope" || got.Events[0].Value != 160_000_000 {
		t.Fatalf("host pressure attribution = %+v", got)
	}
}

func TestMemoryCgroupsRestoresWatermarksAndRecognizesRecreatedScope(t *testing.T) {
	dir := t.TempDir()
	observation := &memoryCgroupObservation{
		rows: []memoryCgroupSample{{row: MemoryCgroupRow{Name: "build.scope", Kind: "lane"},
			key: "lanes.slice/build.scope", identity: 10, eventsKnown: true, oomKills: 2}},
		journal: []memoryJournalKill{{id: "cursor-1", name: "build.scope", cause: "systemd-oomd kill"}},
	}
	probe := func() (*memoryCgroupObservation, error) { return observation, nil }
	first := newMemoryCgroupSampler(probe)
	first.setStateDir(dir)
	if got := first.collect(8); got == nil || len(got.Events) != 1 || got.Events[0].Kind != "oomd_kill" {
		t.Fatalf("initial journal = %+v", got)
	}
	observation.rows[0].oomKills = 3
	observation.journal = append(observation.journal, memoryJournalKill{id: "cursor-2", name: "build.scope", cause: "systemd-oomd kill"})
	restarted := newMemoryCgroupSampler(probe)
	restarted.setStateDir(dir)
	got := restarted.collect(8)
	if got == nil || len(got.Events) != 3 || got.Events[1].Kind != "kernel_oom_kill" || got.Events[1].Value != 1 ||
		got.Events[2].Kind != "oomd_kill" || got.Events[2].Seq != 3 {
		t.Fatalf("restart watermarks = %+v", got)
	}
	observation.rows[0].identity = 11
	observation.rows[0].oomKills = 1
	got = restarted.collect(8)
	if len(got.Events) != 4 || got.Events[3].Kind != "kernel_oom_kill" || got.Events[3].Value != 1 {
		t.Fatalf("recreated scope = %+v", got.Events)
	}
	observation.rows[0].oomKills = 0
	got = restarted.collect(8)
	if len(got.Events) != 4 {
		t.Fatalf("counter reset to zero created event: %+v", got.Events)
	}
	observation.rows[0].oomKills = 1
	got = restarted.collect(8)
	if len(got.Events) != 5 || got.Events[4].Value != 1 {
		t.Fatalf("counter after reset = %+v", got.Events)
	}
}

func TestMemoryCgroupsRejectsInvalidStateAtomically(t *testing.T) {
	for _, tc := range []struct {
		name string
		disk memoryCgroupDiskState
	}{
		{"bad key", memoryCgroupDiskState{Previous: map[string]memoryCgroupDiskPrevious{"good": {}, "": {}}}},
		{"bad cursor", memoryCgroupDiskState{Previous: map[string]memoryCgroupDiskPrevious{"good": {}}, JournalOrder: []string{"good", ""}}},
		{"duplicate cursor", memoryCgroupDiskState{JournalOrder: []string{"same", "same"}}},
		{"oversized event", memoryCgroupDiskState{Seq: 1, Events: []MemoryCgroupEvent{{Seq: 1, Kind: "oomd_kill", Name: "scope", Cause: string(make([]byte, 129))}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			raw, err := json.Marshal(tc.disk)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "memory-cgroups-state.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			sampler := newMemoryCgroupSampler(nil)
			sampler.setStateDir(dir)
			if len(sampler.previous) != 0 || len(sampler.journalSeen) != 0 || len(sampler.journalOrder) != 0 ||
				len(sampler.events) != 0 || sampler.seq != 0 || len(sampler.lastPersisted) != 0 {
				t.Fatalf("invalid state partially restored: %+v", sampler)
			}
		})
	}
}

func TestMemoryCgroupsRateLimitsUnchangedEventWatermark(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(100, 0)
	observation := &memoryCgroupObservation{rows: []memoryCgroupSample{{
		row: MemoryCgroupRow{Name: "worker.scope", Kind: "worker"}, key: "worker.scope", identity: 1,
		anonKnown: true, anonBytes: 1, eventsKnown: true,
	}}}
	sampler := newMemoryCgroupSampler(func() (*memoryCgroupObservation, error) { return observation, nil })
	sampler.now = func() time.Time { return now }
	sampler.setStateDir(dir)
	if sampler.collect(8) == nil || !sampler.lastPersistAt.Equal(now) {
		t.Fatal("initial watermark was not persisted")
	}
	observation.rows[0].anonBytes = 2
	now = now.Add(time.Second)
	if sampler.collect(8) == nil || sampler.lastPersistAt.Equal(now) {
		t.Fatal("routine status read rewrote the watermark")
	}
	now = now.Add(memoryCgroupStateWriteInterval)
	if sampler.collect(8) == nil || !sampler.lastPersistAt.Equal(now) {
		t.Fatal("changed watermark was not persisted after the interval")
	}
	observation.journal = []memoryJournalKill{{id: "cursor-1", name: "worker.scope", cause: "systemd-oomd kill"}}
	now = now.Add(time.Second)
	if sampler.collect(8) == nil || !sampler.lastPersistAt.Equal(now) {
		t.Fatal("new event was not persisted promptly")
	}
}

func TestMemoryCgroupsHeartbeatAfterClearKeepsMeshStateAbsent(t *testing.T) {
	nodeDir := t.TempDir()
	machineDir := t.TempDir()
	restore, err := network.OverrideStateDirectoriesForTesting(nodeDir, machineDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := restore(); err != nil {
			t.Error(err)
		}
	})
	stateDir := network.GetStateDir()
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "machine-key"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := network.ClearState(); err != nil {
		t.Fatal(err)
	}
	observation := &memoryCgroupObservation{rows: []memoryCgroupSample{{
		row: MemoryCgroupRow{Name: "worker.scope", Kind: "worker"}, key: "worker.scope", identity: 1,
	}}}
	sampler := newMemoryCgroupSampler(func() (*memoryCgroupObservation, error) { return observation, nil })
	sampler.setStateDir(filepath.Join(network.GetNodeConfigDir(), "memory-cgroups"))
	if sampler.collect(8) == nil {
		t.Fatal("fixture heartbeat was not collected")
	}
	if network.HasState() {
		t.Fatal("watermark made cleared mesh state appear present")
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("mesh identity directory was recreated: %v", err)
	}
}
