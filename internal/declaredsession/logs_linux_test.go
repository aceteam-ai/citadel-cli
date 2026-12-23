//go:build linux

package declaredsession

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogsBoundedRotationAndEvents(t *testing.T) {
	_, session := fixtureStore(t)
	logs, err := session.OpenLogs(LogPolicy{RotateBytes: 4096, Keep: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(session.Paths().Dir, string(ConsoleLog))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("opening log policy created output")
	}
	raw := bytes.Repeat([]byte("x"), 5*4096+17)
	if err := logs.AppendConsole(raw); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"console.log", "console.log.1", "console.log.2"} {
		info, err := os.Stat(filepath.Join(session.Paths().Dir, name))
		if err != nil || info.Size() > 4096 || info.Mode().Perm() != 0600 {
			t.Fatalf("retained log exceeded policy: %s err=%v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(session.Paths().Dir, "console.log.3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("extra rotated archive retained")
	}
	tail, err := session.ReadLogTail(ConsoleLog, 8)
	if err != nil || string(tail) != "xxxxxxxx" {
		t.Fatalf("bounded tail: %q %v", tail, err)
	}
	event := Event{Kind: "spawn", At: time.Unix(1, 0), Incarnation: strings.Repeat("a", 32), ResolvedExecutable: "/bin/fixture", EnvironmentHash: digest([]byte("synthetic"))}
	if err := logs.AppendEvent(event); err != nil {
		t.Fatal(err)
	}
	event.Reason = "untrusted raw error or secret"
	if err := logs.AppendEvent(event); !errors.Is(err, ErrUnsafe) {
		t.Fatal("free-text diagnostic accepted in event log")
	}
	if _, err := session.ReadLogTail(LogKind("../outside"), 8); !errors.Is(err, ErrConfig) {
		t.Fatal("log tail accepted an arbitrary path")
	}
}

func TestInputAuditFileBackedIntentAndRecordContention(t *testing.T) {
	_, session := fixtureStore(t) // Owner-private files in fixture storage only.
	session.recordWait = holderRecordWait
	logs, err := session.OpenLogs(LogPolicy{RotateBytes: 4096, Keep: 2})
	if err != nil {
		t.Fatal(err)
	}
	h, v, _, f := inputAuditFixture(t)
	h.logs = logs
	guard, err := session.acquire(context.Background(), "record.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer guard.close()
	if reply := h.viewerOperation(holderRequest{viewer: v, frame: f}); !errors.Is(reply.err, ErrBusy) || len(h.terminal.queue) != 0 || h.inputLedger.sequence != 0 || h.storageFailed {
		t.Fatal("held record lock admitted unaudited terminal input")
	}
	if raw, err := session.ReadLogTail(EventsLog, 4096); err != nil || len(raw) != 0 {
		t.Fatal("busy intent appeared in durable history")
	}
	if err := guard.close(); err != nil {
		t.Fatal(err)
	}
	// Each ErrBusy is a complete refusal, not a replay. Explicitly resubmit
	// within a bounded fixture deadline on contended test hosts.
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = h.viewerOperation(holderRequest{viewer: v, frame: f}).err
		if !errors.Is(err, ErrBusy) || time.Now().After(deadline) {
			break
		}
	}
	if err != nil || len(h.terminal.queue) != 1 || len(h.inputLedger.history) != 1 {
		t.Fatal("file-backed intent did not precede queue admission", err)
	}
	raw, err := session.ReadLogTail(EventsLog, 4096)
	if err != nil || len(raw) == 0 || bytes.Contains(raw, f.Data) || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatal("input audit leaked contents or wrote duplicate intents")
	}
	var event Event
	if err := json.Unmarshal(raw, &event); err != nil || validateEvent(event) != nil || event.Input == nil || *event.Input != h.inputLedger.history[0] {
		t.Fatal("durable event differs from actor intent")
	}
	info, err := os.Stat(filepath.Join(session.Paths().Dir, string(EventsLog)))
	if err != nil || info.Mode().Perm() != 0600 || info.Size() > 4096 {
		t.Fatal("input audit escaped owner-private bounded history")
	}
	result := deliveryForIntent(h.inputLedger.history[0])
	h.recordDelivery(result)
	deadline = time.Now().Add(5 * time.Second)
	for !h.flushPending() && time.Now().Before(deadline) {
	}
	raw, err = session.ReadLogTail(EventsLog, 4096)
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	if err != nil || len(lines) != 2 || bytes.Contains(raw, f.Data) || h.storageFailed || len(h.eventsPending) != 0 {
		t.Fatal("file-backed outcome was lost, replayed or exposed input text")
	}
	var outcome Event
	if json.Unmarshal(lines[1], &outcome) != nil || validateEvent(outcome) != nil || outcome.Kind != "input_outcome" || outcome.InputOutcome == nil || *outcome.InputOutcome != result {
		t.Fatal("file-backed outcome differs from worker metadata")
	}
}
