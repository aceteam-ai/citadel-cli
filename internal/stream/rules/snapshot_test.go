package rules

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/stream/event"
)

// shieldEvents replays a fixture exactly like shieldEvaluate does.
func shieldEvents(t *testing.T, pack *Pack, fixture shieldFixture) []event.Event {
	t.Helper()
	var out []event.Event
	var offset, count uint64
	for _, line := range bytes.SplitAfter(fixture.data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		count++
		stamp := int64(count) * int64(time.Millisecond)
		meta := event.Envelope{Seq: count, TMonoNS: stamp, TWallNS: shieldReplayEpochNS + stamp, ClockState: "offline_replay", SourceID: fixture.name, NodeID: "offline-eval", RawRef: fixture.name + ":" + strconv.FormatUint(offset, 10)}
		parsed, err := event.Parse(pack.Manifest.Parser, string(line), meta, pack.ParserOptions())
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, parsed)
		offset += uint64(len(line))
	}
	return out
}

type step struct {
	ev      *event.Event
	advance int64
}

// runSplit evaluates steps, and when split >= 0 snapshots and restores the
// engine before step split, the same as a checkpoint followed by a restart.
func runSplit(t *testing.T, pack *Pack, steps []step, split int) ([]Alert, EngineStats) {
	t.Helper()
	e, err := NewEngine(pack, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var out []Alert
	for i, s := range steps {
		if i == split {
			data, err := e.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if e, err = RestoreEngine(pack, Options{}, data); err != nil {
				t.Fatalf("restore at %d: %v", i, err)
			}
			again, err := e.Snapshot()
			if err != nil || !bytes.Equal(data, again) {
				t.Fatalf("restored engine does not snapshot to the same bytes at %d", i)
			}
		}
		var got []Alert
		if s.ev != nil {
			got, err = e.Evaluate(*s.ev)
		} else {
			got, err = e.Advance(s.advance)
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, got...)
	}
	SortAlerts(out)
	return out, e.Stats()
}

func TestSnapshotRestoreAtEverySplitMatchesUninterruptedShieldRuns(t *testing.T) {
	pack := shieldPack(t)
	fixtures, _ := shieldFixtures(t)
	for _, fixture := range fixtures {
		events := shieldEvents(t, pack, fixture)
		steps := make([]step, len(events))
		for i := range events {
			steps[i] = step{ev: &events[i]}
		}
		want, wantStats := runSplit(t, pack, steps, -1)
		for split := 0; split <= len(steps); split++ {
			got, gotStats := runSplit(t, pack, steps, split)
			if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotStats, wantStats) {
				t.Fatalf("%s: restore before step %d changed the result", fixture.name, split)
			}
		}
	}
}

func TestSnapshotRestorePreservesEveryOperatorKind(t *testing.T) {
	pack := loadTestPack(t,
		testRuleFile{id: "failed", body: testDetection("failure")},
		testRuleFile{id: "success", body: testDetection("success")},
		testRuleFile{id: "failures", body: testCorrelation("event_count", "failed", "source.ip", "    gte: 3\n")},
		testRuleFile{id: "r5", body: testCorrelation("temporal_ordered", "failures, success", "source.ip", "")},
		testRuleFile{id: "spray", body: testCorrelation("value_count", "failed", "source.ip", "    gte: 2\n    field: user.name\n")},
		testRuleFile{id: "bucket", body: testCorrelation("event_count", "failed", "source.ip", "    gte: 2\n") + "x-aceteam:\n  window: tumbling\n"},
		testRuleFile{id: "dedup", body: testDetection("failure") + "x-aceteam:\n  group_by: [source.ip]\n  dedup: 10s\n"},
		testRuleFile{id: "rate", body: testDetection("failure") + "x-aceteam:\n  group_by: [source.ip]\n  rate:\n    capacity: 1\n    every: 10s\n"},
		testRuleFile{id: "silence", body: testDetection("heartbeat") + "x-aceteam:\n  group_by: [source.ip]\n  absence: 5s\n"},
		testRuleFile{id: "silent", body: testCorrelation("event_count", "silence", "source.ip", "    gte: 1\n")},
	)
	var steps []step
	add := func(at time.Duration, action, host, user string) {
		ev := syntheticEvent(at, action, host, user)
		steps = append(steps, step{ev: &ev})
	}
	add(0, "heartbeat", "one", "u")
	for i := 1; i <= 4; i++ {
		add(time.Duration(i)*time.Second, "failure", "one", "user"+strconv.Itoa(i))
	}
	add(5*time.Second, "failure", "two", "x")
	steps = append(steps, step{advance: int64(6 * time.Second)})
	add(7*time.Second, "success", "one", "user1")
	add(12*time.Second, "failure", "one", "late")
	steps = append(steps, step{advance: int64(30 * time.Second)})
	add(31*time.Second, "heartbeat", "two", "u")
	steps = append(steps, step{advance: int64(40 * time.Second)})

	want, wantStats := runSplit(t, pack, steps, -1)
	for _, id := range []string{"r5", "spray", "bucket", "dedup", "rate", "silent"} {
		if len(alertsFor(want, id)) == 0 {
			t.Fatalf("scenario does not exercise %s: %+v", id, want)
		}
	}
	for split := 0; split <= len(steps); split++ {
		got, gotStats := runSplit(t, pack, steps, split)
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotStats, wantStats) {
			t.Fatalf("restore before step %d changed the result:\n got %+v\nwant %+v", split, got, want)
		}
	}
}

func TestSnapshotNeverContainsRawEvidenceOrUngroupedFields(t *testing.T) {
	pack := loadTestPack(t, testRuleFile{id: "silence", body: testDetection("heartbeat") + "x-aceteam:\n  group_by: [source.ip]\n  absence: 5s\n"})
	e, _ := NewEngine(pack, Options{})
	ev := syntheticEvent(0, "heartbeat", "one", "secret-user-name")
	if _, err := e.Evaluate(ev); err != nil {
		t.Fatal(err)
	}
	data, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"secret-user-name", "evidence sentinel"} {
		if strings.Contains(string(data), leak) {
			t.Fatalf("snapshot retained %q", leak)
		}
	}
}

func TestRestoreRefusesForeignOrDamagedSnapshots(t *testing.T) {
	pack := loadTestPack(t, r5TestRules()...)
	e, _ := NewEngine(pack, Options{})
	evaluateEvents(t, e, syntheticEvent(time.Second, "failure", "one", "u"))
	good, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreEngine(pack, Options{}, good); err != nil {
		t.Fatal(err)
	}
	other := loadTestPack(t, testRuleFile{id: "failed", body: testDetection("failure")})
	if _, err := RestoreEngine(other, Options{}, good); err == nil {
		t.Fatal("restored a snapshot from another pack")
	}
	var decoded map[string]any
	if err := json.Unmarshal(good, &decoded); err != nil {
		t.Fatal(err)
	}
	mutate := func(f func(map[string]any)) []byte {
		var m map[string]any
		_ = json.Unmarshal(good, &m)
		f(m)
		b, _ := json.Marshal(m)
		return b
	}
	cases := map[string][]byte{
		"empty":     nil,
		"truncated": good[:len(good)/2],
		"format":    mutate(func(m map[string]any) { m["format"] = "stream.engine-state.v0" }),
		"unknown":   mutate(func(m map[string]any) { m["extra"] = true }),
		"watermark": mutate(func(m map[string]any) { m["watermark"] = "999999999999" }),
		"rule":      mutate(func(m map[string]any) { delete(m["rules"].(map[string]any), "r5") }),
	}
	for name, data := range cases {
		if _, err := RestoreEngine(pack, Options{}, data); err == nil {
			t.Fatalf("%s snapshot was accepted", name)
		}
	}
	eventMode, _ := NewEngine(pack, Options{TimeMode: "event"})
	if _, err := eventMode.Snapshot(); err == nil {
		t.Fatal("event-time engine state was checkpointed")
	}
}
