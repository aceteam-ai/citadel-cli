package resmon

import (
	"context"
	"testing"
)

func TestTopRSSWith_RanksSkipsManagedAndExcluded(t *testing.T) {
	managedFull := "aaaa567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	otherFull := "bbbb567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	p := fakeProbe{
		idToName: map[string]string{managedFull: "citadel-vllm", otherFull: "webapp"},
		cgroups: map[int]string{
			10: "0::/system.slice/docker-" + managedFull + ".scope",
			20: "0::/system.slice/docker-" + otherFull + ".scope",
		},
		comms: map[int]string{10: "python3", 20: "node", 30: "codex", 40: "build", 50: "tiny", 60: "gpuproc"},
		rss: map[int]uint64{
			10: uint64(30 * gib), // managed: skipped
			20: uint64(4 * gib),
			30: uint64(9 * gib),
			40: uint64(6 * gib),
			50: uint64(1 * gib),
			60: uint64(50 * gib), // excluded: already a GPU consumer
			70: 0,                // kernel thread
		},
	}
	got := topRSSWith(context.Background(), p, []int{10, 20, 30, 40, 50, 60, 70}, nil, map[int]bool{60: true}, 3)
	if len(got) != 3 {
		t.Fatalf("want 3 consumers, got %d: %+v", len(got), got)
	}
	want := []struct {
		pid   int
		owner string
		kind  OwnerKind
	}{
		{30, "host:codex", OwnerHost},
		{40, "host:build", OwnerHost},
		{20, "container:webapp", OwnerContainer},
	}
	for i, w := range want {
		c := got[i]
		if c.PID != w.pid || c.Owner != w.owner || c.Kind != w.kind {
			t.Errorf("row %d = %+v, want pid=%d owner=%s kind=%s", i, c, w.pid, w.owner, w.kind)
		}
		if c.VRAMBytes != 0 || c.CPUPercent != -1 || c.Reclaimable {
			t.Errorf("row %d: unexpected VRAM/CPU/reclaimable %+v", i, c)
		}
	}
}

func TestTopRSSWith_EmptyAndZeroN(t *testing.T) {
	p := fakeProbe{rss: map[int]uint64{1: uint64(gib)}}
	if got := topRSSWith(context.Background(), p, []int{1}, nil, nil, 0); got != nil {
		t.Errorf("n=0 should return nil, got %+v", got)
	}
	if got := topRSSWith(context.Background(), p, nil, nil, nil, 5); len(got) != 0 {
		t.Errorf("no pids should return no consumers, got %+v", got)
	}
}
