package laneinventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func threadFor(i int) string { return fmt.Sprintf("019a8f2c-1234-4567-8abc-%012d", i) }

// manyLanes is n panes, each running a codex harness on its own thread.
func manyLanes(n int, summary func(context.Context, string, string) (Transcript, error)) Collector {
	return Collector{Deps: Deps{
		UID: 1000,
		Panes: func(context.Context) ([]RawPane, error) {
			var out []RawPane
			for i := 0; i < n; i++ {
				out = append(out, RawPane{Session: "lane", Window: "@1", Target: fmt.Sprintf("%%%d", i), Command: "bash", Cwd: "/fixture", PID: int32(100 + 2*i), ServerPID: 9, TTY: fmt.Sprintf("/dev/pts/%d", i)})
			}
			return out, nil
		},
		Processes: func(context.Context) ([]Process, error) {
			var out []Process
			for i := 0; i < n; i++ {
				tty := fmt.Sprintf("/dev/pts/%d", i)
				out = append(out, Process{PID: int32(100 + 2*i), Parent: 9, UID: 1000, TTY: tty}, Process{PID: int32(101 + 2*i), Parent: int32(100 + 2*i), UID: 1000, TTY: tty})
			}
			return out, nil
		},
		Argv: func(_ context.Context, p Process) ([]string, error) {
			if p.PID%2 == 1 {
				return []string{"/usr/bin/codex", "resume", threadFor(int(p.PID-101) / 2)}, nil
			}
			return []string{"bash"}, nil
		},
		Transcript: summary,
	}}
}

func TestTranscriptObjectPerBoundLane(t *testing.T) {
	var asked []string
	c := manyLanes(2, func(_ context.Context, harness, id string) (Transcript, error) {
		asked = append(asked, harness+":"+id)
		return Transcript{Turns: 12, TurnsExact: true, LastTurnAt: "2026-11-01T00:00:12Z", Bytes: 4096, AdapterVersion: "codex/1", Digest: "last words"}, nil
	})
	r, err := c.Collect(context.Background())
	if err != nil || len(r.Panes) != 2 {
		t.Fatalf("collect: %v %d", err, len(r.Panes))
	}
	if strings.Join(asked, ",") != "codex:"+threadFor(0)+",codex:"+threadFor(1) {
		t.Fatalf("summaries asked for %v", asked)
	}
	raw, err := Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Panes []struct {
			Transcript map[string]any `json:"transcript"`
			PanePID    any            `json:"PanePID"`
		} `json:"panes"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	got := decoded.Panes[0].Transcript
	want := map[string]any{"available": true, "turns": float64(12), "turns_exact": true, "last_turn_at": "2026-11-01T00:00:12Z",
		"bytes": float64(4096), "adapter_version": "codex/1", "digest": "last words"}
	if len(got) != len(want) {
		t.Fatalf("transcript object %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("transcript[%s] = %v, want %v", k, got[k], v)
		}
	}
	if decoded.Panes[0].PanePID != nil || strings.Contains(string(raw), "PanePID") || strings.Contains(string(raw), "ServerPID") {
		t.Fatal("in-process pane identity serialized")
	}
}

func TestTranscriptAbsentWithoutASeamOrAThread(t *testing.T) {
	r, err := manyLanes(1, nil).Collect(context.Background())
	if err != nil || r.Panes[0].Transcript != nil {
		t.Fatalf("a collector with no seam reports a transcript: %v %+v", err, r.Panes[0].Transcript)
	}
	// A lane with no observed session has no transcript object at all.
	c := fixture()
	called := false
	c.Deps.Argv = func(context.Context, Process) ([]string, error) { return []string{"bash"}, nil }
	c.Deps.Transcript = func(context.Context, string, string) (Transcript, error) { called = true; return Transcript{}, nil }
	r, err = c.Collect(context.Background())
	if err != nil || called || r.Panes[0].Transcript != nil {
		t.Fatalf("unbound lane asked for a summary: called=%v %+v", called, r.Panes[0].Transcript)
	}
}

func TestTranscriptReaderFailureIsUnavailableNotAnError(t *testing.T) {
	c := manyLanes(1, func(context.Context, string, string) (Transcript, error) {
		return Transcript{Digest: "must not appear"}, errors.New("disk detail /home/u/.codex/x")
	})
	r, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := Encode(r)
	if !strings.Contains(string(raw), `"transcript":{"available":false,"turns":0,"turns_exact":false,"bytes":0}`) ||
		strings.Contains(string(raw), "must not appear") || strings.Contains(string(raw), "disk detail") {
		t.Fatalf("failed summary rendered as %s", raw)
	}
}

func TestTranscriptDigestIsScrubbedAndCutOnEncode(t *testing.T) {
	const secret = "sk-ant-api03-" + "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGH"
	long := strings.Repeat("é", MaxDigestRunes+50)
	for name, digest := range map[string]string{
		"secret":  "the key is " + secret + " ok",
		"long":    long,
		"control": "line\x1b[31m one\x00 two",
		"url":     "see https://example.invalid/page",
	} {
		t.Run(name, func(t *testing.T) {
			r, err := manyLanes(1, func(context.Context, string, string) (Transcript, error) {
				return Transcript{Turns: 1, Digest: digest, AdapterVersion: "codex/1"}, nil
			}).Collect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			raw, err := Encode(r)
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				Panes []struct{ Transcript Transcript } `json:"panes"`
			}
			if json.Unmarshal(raw, &out) != nil {
				t.Fatal("invalid json")
			}
			got := out.Panes[0].Transcript.Digest
			if n := len([]rune(got)); n > MaxDigestRunes {
				t.Fatalf("digest of %d runes", n)
			}
			if strings.Contains(string(raw), secret) || strings.ContainsAny(got, "\x1b\x00") {
				t.Fatalf("digest not scrubbed: %q", got)
			}
			if name == "url" && !strings.Contains(got, "example.invalid") {
				t.Fatal("an ordinary URL was dropped from the digest")
			}
		})
	}
	// Encode scrubs even a collector that skipped it.
	r := Report{Panes: []Pane{{Harness: "codex", ThreadID: threadFor(1), Transcript: &Transcript{Available: true, Digest: "x " + secret}}}}
	raw, _ := Encode(r)
	if strings.Contains(string(raw), secret) {
		t.Fatal("encode published an unscrubbed digest")
	}
}

func TestTranscriptFieldsAreClosedShapes(t *testing.T) {
	r := Report{Panes: []Pane{{Harness: "codex", ThreadID: threadFor(1), Transcript: &Transcript{
		Available: true, Turns: -4, Bytes: -9, LastTurnAt: "/etc/passwd", AdapterVersion: "codex/1 see /etc/passwd"}}}}
	raw, _ := Encode(r)
	var out struct {
		Panes []struct{ Transcript Transcript } `json:"panes"`
	}
	_ = json.Unmarshal(raw, &out)
	got := out.Panes[0].Transcript
	if got.Turns != 0 || got.Bytes != 0 || got.LastTurnAt != "" || got.AdapterVersion != "" || !got.Available {
		t.Fatalf("open-shaped fields survived: %+v", got)
	}
	// A transcript on a lane with no supported harness is dropped.
	r = Report{Panes: []Pane{{Harness: "other", Transcript: &Transcript{Available: true, Digest: "x"}}}}
	if raw, _ := Encode(r); strings.Contains(string(raw), "transcript") {
		t.Fatal("transcript object on an unsupported lane")
	}
}

func TestTranscriptReportStaysWithinItsSizeBound(t *testing.T) {
	if MaxTranscriptLanes != 16 || MaxDigestRunes != 280 {
		t.Fatal("unreviewed bound change")
	}
	var mu sync.Mutex
	calls := 0
	// The worst digest for JSON: every rune escapes to six bytes.
	worst := strings.Repeat("<", MaxDigestRunes)
	c := manyLanes(MaxPanes, func(context.Context, string, string) (Transcript, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return Transcript{Turns: 50, TurnsExact: false, LastTurnAt: "2026-11-01T00:00:12Z", Bytes: 1 << 40, AdapterVersion: "codex/1", Digest: worst}, nil
	})
	r, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if calls != MaxTranscriptLanes || !r.Truncated {
		t.Fatalf("summaries computed for %d lanes (truncated=%v), want %d", calls, r.Truncated, MaxTranscriptLanes)
	}
	withSummary, withoutSummary := 0, 0
	for _, p := range r.Panes {
		if p.Transcript != nil && p.Transcript.Available {
			withSummary++
		} else if p.Transcript != nil {
			withoutSummary++
		}
	}
	if withSummary != MaxTranscriptLanes || withoutSummary != len(r.Panes)-MaxTranscriptLanes {
		t.Fatalf("with=%d without=%d", withSummary, withoutSummary)
	}
	raw, err := Encode(r)
	if err != nil || len(raw)+1 > MaxBytes || !json.Valid(raw) {
		t.Fatalf("report of %d bytes (%v) over the %d bound", len(raw), err, MaxBytes)
	}
	// One transcript object is small even at its worst.
	one, _ := json.Marshal(Transcript{Available: true, Turns: 1 << 30, TurnsExact: true, LastTurnAt: "2026-11-01T00:00:12.123456789+00:00", Bytes: 1 << 62, AdapterVersion: "codex/999999", Digest: worst})
	if len(one) > 2300 {
		t.Fatalf("one transcript object is %d bytes", len(one))
	}
}

func TestTranscriptDigestsAreShedBeforeLaneRows(t *testing.T) {
	var panes []Pane
	for i := 0; i < MaxTranscriptLanes; i++ {
		panes = append(panes, Pane{Session: "s", Target: fmt.Sprintf("%%%d", i), Harness: "codex", ThreadID: threadFor(i),
			Cwd:        strings.Repeat("c", 2000),
			Transcript: &Transcript{Available: true, Turns: 3, Digest: strings.Repeat("<", MaxDigestRunes)}})
	}
	for i := 0; i < 20; i++ {
		panes = append(panes, Pane{Session: "s", Target: fmt.Sprintf("%%x%d", i), Harness: "other", Cwd: strings.Repeat("d", 1500)})
	}
	raw, err := Encode(Report{Panes: panes})
	if err != nil || len(raw)+1 > MaxBytes {
		t.Fatalf("encode: %v %d", err, len(raw))
	}
	var out Report
	if json.Unmarshal(raw, &out) != nil || !out.Truncated {
		t.Fatal("shedding is not flagged")
	}
	for _, p := range out.Panes {
		if p.Transcript != nil && p.Transcript.Digest != "" {
			t.Fatal("a digest survived while the report was over its bound")
		}
		if p.Transcript != nil && !p.Transcript.Available {
			t.Fatal("a lane summary was lost")
		}
	}
}

// Two harnesses in one pane: the thread belongs to the first, and the report
// names only that harness's processes, so a job bound to the other is refused
// by the resolver rather than handed the first one's conversation.
func TestPaneRecordsWhichProcessesTheThreadCameFrom(t *testing.T) {
	c := manyLanes(1, nil)
	c.Deps.Processes = func(context.Context) ([]Process, error) {
		return []Process{
			{PID: 100, Parent: 9, UID: 1000, TTY: "/dev/pts/0"},
			{PID: 101, Parent: 100, UID: 1000, TTY: "/dev/pts/0"},
			{PID: 102, Parent: 100, UID: 1000, TTY: "/dev/pts/0"},
			{PID: 103, Parent: 101, UID: 1000, TTY: "/dev/pts/0"},
		}, nil
	}
	c.Deps.Argv = func(_ context.Context, p Process) ([]string, error) {
		switch p.PID {
		case 101:
			return []string{"/usr/bin/codex", "resume", threadFor(1)}, nil
		case 102:
			return []string{"/usr/bin/codex", "resume", threadFor(2)}, nil
		case 103:
			return []string{"/usr/bin/codex"}, nil
		}
		return []string{"bash"}, nil
	}
	r, err := c.Collect(context.Background())
	if err != nil || len(r.Panes) != 1 {
		t.Fatal(err)
	}
	p := r.Panes[0]
	if p.PanePID != 100 || p.ServerPID != 9 || p.ThreadID != threadFor(1) {
		t.Fatalf("pane %+v", p)
	}
	if fmt.Sprint(p.HarnessPIDs) != "[101 103]" {
		t.Fatalf("harness processes %v, want only the first harness and its child", p.HarnessPIDs)
	}
}

// nestedPane is a pane whose first harness (101) has a child process 103 and a
// sibling 102 that is a separate top-level harness.
func nestedPane(argv func(pid int32) []string, thread func(pid int32) string) Collector {
	c := manyLanes(1, nil)
	c.Deps.Processes = func(context.Context) ([]Process, error) {
		return []Process{
			{PID: 100, Parent: 9, UID: 1000, TTY: "/dev/pts/0"},
			{PID: 101, Parent: 100, UID: 1000, TTY: "/dev/pts/0"},
			{PID: 102, Parent: 100, UID: 1000, TTY: "/dev/pts/0"},
			{PID: 103, Parent: 101, UID: 1000, TTY: "/dev/pts/0"},
		}, nil
	}
	c.Deps.Argv = func(_ context.Context, p Process) ([]string, error) { return argv(p.PID), nil }
	if thread != nil {
		c.Deps.ThreadID = func(_ context.Context, p Process, _ string) (string, error) { return thread(p.PID), nil }
	}
	return c
}

func TestPaneKeepsADifferentKindNestedHarnessOutOfTheTree(t *testing.T) {
	c := nestedPane(func(pid int32) []string {
		switch pid {
		case 101:
			return []string{"/usr/bin/codex", "resume", threadFor(1)}
		case 103:
			return []string{"/usr/bin/claude", "--resume", threadFor(5)}
		}
		return []string{"bash"}
	}, nil)
	r, err := c.Collect(context.Background())
	if err != nil || len(r.Panes) != 1 {
		t.Fatal(err)
	}
	p := r.Panes[0]
	if p.Harness != "codex" || fmt.Sprint(p.HarnessPIDs) != "[101]" || p.PIDThreads[103] != "" || len(p.PIDThreads) != 1 {
		t.Fatalf("a nested harness of another kind joined the tree: %+v %v", p.HarnessPIDs, p.PIDThreads)
	}
}

func TestPaneRecordsEachNestedProcessesOwnSession(t *testing.T) {
	// A nested same-kind harness that names its own session on argv.
	c := nestedPane(func(pid int32) []string {
		switch pid {
		case 101:
			return []string{"/usr/bin/codex", "resume", threadFor(1)}
		case 103:
			return []string{"/usr/bin/codex", "resume", threadFor(9)}
		case 102:
			return []string{"/usr/bin/codex", "resume", threadFor(2)}
		}
		return []string{"bash"}
	}, nil)
	r, _ := c.Collect(context.Background())
	p := r.Panes[0]
	if p.ThreadID != threadFor(1) || p.PIDThreads[101] != threadFor(1) || p.PIDThreads[103] != threadFor(9) || len(p.PIDThreads) != 2 {
		t.Fatalf("threads %v first=%s", p.PIDThreads, p.ThreadID)
	}
	// A nested process with no argv session is read through its open files,
	// even though the first harness already named its session.
	var asked []int32
	c = nestedPane(func(pid int32) []string {
		switch pid {
		case 101:
			return []string{"/usr/bin/codex", "resume", threadFor(1)}
		case 103:
			return []string{"/usr/bin/codex"}
		}
		return []string{"bash"}
	}, func(pid int32) string {
		asked = append(asked, pid)
		return threadFor(7)
	})
	r, _ = c.Collect(context.Background())
	p = r.Panes[0]
	if fmt.Sprint(asked) != "[103]" || p.ThreadID != threadFor(1) || p.PIDThreads[103] != threadFor(7) {
		t.Fatalf("asked %v threads %v first=%s", asked, p.PIDThreads, p.ThreadID)
	}
	// The serialized report never carries any of it.
	raw, _ := Encode(r)
	if strings.Contains(string(raw), "PIDThreads") || strings.Contains(string(raw), threadFor(7)) {
		t.Fatalf("per process sessions serialized: %s", raw)
	}
}
