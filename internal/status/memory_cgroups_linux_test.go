//go:build linux

package status

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestScanMemoryCgroupTreeFixture(t *testing.T) {
	root := t.TempDir()
	write := func(relative, value string) {
		t.Helper()
		path := filepath.Join(root, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("cgroup.controllers", "memory cpu")
	write("memory.current", "990000000\n")
	write("memory.pressure", "some avg10=4.00 avg60=25.00 total=1\nfull avg10=0.00 total=0\n")
	write("lanes.slice/build.scope/memory.current", "990000000\n")
	write("lanes.slice/build.scope/memory.max", "1000000000\n")
	write("lanes.slice/build.scope/memory.stat", "anon 800000000\nfile 100000000\n")
	write("lanes.slice/build.scope/memory.swap.current", "0\n")
	write("lanes.slice/build.scope/memory.pressure", "some avg10=12.00 avg60=0.00 total=1\n")
	write("lanes.slice/build.scope/memory.events.local", "max 4\noom_kill 2\n")
	observation, err := scanMemoryCgroupTree(root)
	if err != nil || !observation.rootPressureOK || observation.rootPressure != 25 || len(observation.rows) != 2 {
		t.Fatalf("fixture scan = %+v, %v", observation, err)
	}
	row := observation.rows[1]
	if row.row.Kind != "lane" || row.row.CurrentMB != 990 || row.row.AnonMB == nil || *row.row.AnonMB != 800 ||
		row.row.SwapMB == nil || *row.row.SwapMB != 0 || !row.eventsKnown || row.oomKills != 2 {
		t.Fatalf("fixture lane = %+v", row)
	}
}

func TestMemoryCgroupRootRejectsV1AndMissingMemorySource(t *testing.T) {
	if _, err := userMemoryCgroupRoot([]byte("11:memory:/user.slice/user-1000.slice\n"), "1000"); err == nil {
		t.Fatal("cgroup v1 was accepted")
	}
	root, err := userMemoryCgroupRoot([]byte("0::/user.slice/user-1000.slice/user@1000.service/app.slice\n"), "1000")
	if err != nil || root != "/sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service/app.slice" {
		t.Fatalf("cgroup v2 root = %q, %v", root, err)
	}
	fixture := t.TempDir()
	if err := os.WriteFile(filepath.Join(fixture, "cgroup.controllers"), []byte("\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := scanMemoryCgroupTree(fixture); err == nil {
		t.Fatal("missing memory source was accepted")
	}
	if err := os.WriteFile(filepath.Join(fixture, "memory.current"), []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := scanMemoryCgroupTree(fixture); err != nil {
		t.Fatalf("leaf memory source was rejected: %v", err)
	}
}

func TestParseOOMDJournalUsesUnitAndFixedCause(t *testing.T) {
	raw := []byte(`{"__CURSOR":"cursor-1","MESSAGE":"Killed /user.slice/user-1000.slice/user@1000.service/lanes.slice/build.scope due to memory pressure"}` + "\n" +
		`{"__CURSOR":"cursor-2","MESSAGE":"Killed /tmp/private-secret due to swap pressure"}` + "\n")
	kills := parseOOMDJournal(raw, "/sys/fs/cgroup/user.slice/user-1000.slice/user@1000.service/lanes.slice")
	if len(kills) != 1 || kills[0].name != "build.scope" || kills[0].cause != "systemd-oomd memory pressure" || strings.Contains(kills[0].cause, "/") {
		t.Fatalf("journal projection = %+v", kills)
	}
}

func TestScanMemoryCgroupTreeRefusesOversizedDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("memory"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "memory.current"), []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < cgroupTreeLimit+1; i++ {
		name := filepath.Join(root, "lane-"+strings.Repeat("0", 3)+"-"+string(rune('a'+i/26))+string(rune('a'+i%26))+".scope")
		if err := os.Mkdir(name, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := scanMemoryCgroupTree(root); err == nil {
		t.Fatal("oversized tree was accepted")
	}
}

func TestScanMemoryCgroupTreeStaysWithinWorkerSubtree(t *testing.T) {
	parent := t.TempDir()
	worker := filepath.Join(parent, "worker.scope")
	if err := os.Mkdir(worker, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worker, "memory.current"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(parent, "other.scope")
	if err := os.Mkdir(sibling, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < cgroupTreeLimit+1; i++ {
		name := filepath.Join(sibling, "ignored-"+string(rune('a'+i/26))+string(rune('a'+i%26)))
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := scanMemoryCgroupTree(worker)
	if err != nil || len(got.rows) != 1 || got.rows[0].row.Name != "worker.scope" {
		t.Fatalf("worker subtree scan = %+v, %v", got, err)
	}
}

func TestScanMemoryCgroupTreeCountsOnlyDirectoriesTowardScopeBudget(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "memory.current"), []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < cgroupTreeLimit; i++ {
		if err := os.WriteFile(filepath.Join(root, "control-"+strconv.Itoa(i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	lane := filepath.Join(root, "lanes.slice", "build.scope")
	if err := os.MkdirAll(lane, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lane, "memory.current"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := scanMemoryCgroupTree(root)
	if err != nil || len(got.rows) != 2 || got.rows[1].row.Kind != "lane" {
		t.Fatalf("control files hid a lane scope: %+v, %v", got, err)
	}
}

func TestScanMemoryCgroupTreeBoundsAllDirectoryEntries(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "memory.current"), []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < cgroupTreeEntryLimit; i++ {
		if err := os.WriteFile(filepath.Join(root, "control-"+strconv.Itoa(i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := scanMemoryCgroupTree(root); err == nil {
		t.Fatal("unbounded directory entries were accepted")
	}
}
