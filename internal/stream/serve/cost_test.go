//go:build !windows

package serve

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/stream/event"
	"github.com/aceteam-ai/citadel-cli/internal/stream/rules"
)

// TestCheckpointCostAtFiftyThousandKeys measures what one alert commit costs
// when the engine holds 50,000 keyed windows: a whole-state snapshot plus the
// fsynced transaction. It reports the numbers; it does not gate on them.
func TestCheckpointCostAtFiftyThousandKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("measurement")
	}
	dir := t.TempDir()
	digest := writePack(t, dir, testRules)
	pack, err := rules.LoadPack(filepath.Join(dir, packsDir, strings.TrimPrefix(digest, "sha256:")))
	if err != nil {
		t.Fatal(err)
	}
	engine, err := rules.NewEngine(pack, rules.Options{StreamID: "cost", DefinitionDigest: "sha256:" + strings.Repeat("0", 64)})
	if err != nil {
		t.Fatal(err)
	}
	const keys = 50000
	for i := 0; i < keys; i++ {
		ip := fmt.Sprintf("10.%d.%d.%d", i/65536, (i/256)%256, i%256)
		env := event.Envelope{Seq: uint64(i + 1), TMonoNS: int64(i + 1), TWallNS: int64(i + 1), ClockState: "synthetic", SourceID: "auth", RawRef: fmt.Sprintf("auth:%d", i)}
		ev, err := event.Parse("openssh", failLine(ip, i), env, pack.ParserOptions())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := engine.Evaluate(ev); err != nil {
			t.Fatal(err)
		}
	}
	store, err := OpenStore(filepath.Join(dir, storeFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var snap, commit time.Duration
	var size int
	const rounds = 3
	for round := 0; round < rounds; round++ {
		start := time.Now()
		data, err := engine.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		mid := time.Now()
		alert := OutboxAlert{AlertID: fmt.Sprintf("%064d", round), StreamID: "cost", DefinitionDigest: "d", Record: []byte(`{}`), CreatedNS: 1}
		if err := store.Commit(Checkpoint{StreamID: "cost", DefinitionDigest: "d", PackDigest: digest, ClockNS: keys + 1, WallNS: 1, Sources: map[string]Position{}, Engine: data, UpdatedNS: 1}, []OutboxAlert{alert}); err != nil {
			t.Fatal(err)
		}
		snap += mid.Sub(start)
		commit += time.Since(mid)
		size = len(data)
	}
	if active := engine.Stats().State["failures"].ActiveKeys; active != keys {
		t.Fatalf("expected %d active keys, got %d", keys, active)
	}
	t.Logf("50k keys: snapshot %d KiB, snapshot %.1f ms, fsynced commit %.1f ms (mean of %d)", size>>10, float64(snap.Microseconds())/rounds/1000, float64(commit.Microseconds())/rounds/1000, rounds)
}
