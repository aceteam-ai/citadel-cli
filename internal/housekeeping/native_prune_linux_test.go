//go:build linux

package housekeeping

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A store with a file held open by a live process is left alone even when the
// filesystem is below its threshold.
func TestNativePruneLeavesStoreWithOpenHandleAlone(t *testing.T) {
	journal, now := journalFixture(t)
	root := storeFixture(t, "pnpm_store")
	held, err := os.Create(filepath.Join(root, "v10", "files", "0a", "in-use"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	fake := &fakePrune{free: map[string]uint64{root: 1}}
	env := fake.env(now)
	env.OpenHandles = ObserveOpenHandles
	receipt, err := RunNativePrune(context.Background(), journal,
		Policy{Version: 1, Targets: []PolicyTarget{{ID: "pnpm-a", Kind: "pnpm_store", Root: root, KeepFreeBytes: 10}}}, env)
	if err != nil || len(fake.calls) != 0 || receipt.Targets[0].Reason != "open_handles" {
		t.Fatalf("store with open handle pruned: %+v %v", receipt, err)
	}
}
