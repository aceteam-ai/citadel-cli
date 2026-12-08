//go:build linux || darwin

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/clilog"
	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
	"github.com/spf13/cobra"
)

const (
	showClaudeID = "11111111-2222-4333-8444-555555555555"
	showCodexID  = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
)

func showLine(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw) + "\n"
}

func showStamp(i int) string {
	return time.Date(2026, 11, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339)
}

func writeShowFile(t *testing.T, home, rel, body string) {
	t.Helper()
	p := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// showHome builds a synthetic home with a 60 turn Claude session and a 60 turn
// Codex session. Nothing here touches the operator's real harness files.
func showHome(t *testing.T, extra string) string {
	home := t.TempDir()
	var claude, codex strings.Builder
	codex.WriteString(showLine(map[string]any{"timestamp": showStamp(0), "type": "session_meta", "payload": map[string]any{"id": showCodexID, "cli_version": "0.158.0"}}))
	for i := 0; i < 60; i++ {
		text := fmt.Sprintf("claude-turn-%02d %s", i, extra)
		claude.WriteString(showLine(map[string]any{"type": "assistant", "uuid": fmt.Sprintf("u%d", i), "timestamp": showStamp(i), "version": "2.1.332",
			"message": map[string]any{"id": fmt.Sprintf("m%d", i), "role": "assistant", "content": []map[string]any{{"type": "text", "text": text}}}}))
		codex.WriteString(showLine(map[string]any{"timestamp": showStamp(i), "type": "response_item",
			"payload": map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": fmt.Sprintf("codex-turn-%02d %s", i, extra)}}}}))
	}
	writeShowFile(t, home, ".claude/projects/-work/"+showClaudeID+".jsonl", claude.String())
	day := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	ms := day.UnixMilli()
	codexV7 := fmt.Sprintf("%08x-%04x-7000-8000-%012x", ms>>16, ms&0xffff, 9)
	writeShowFile(t, home, ".codex/sessions/2026/11/05/rollout-2026-11-05T12-00-00-"+codexV7+".jsonl", codex.String())
	t.Setenv("SHOW_CODEX_ID", codexV7)
	return home
}

func showCommand(t *testing.T, home string, panes []laneinventory.Pane, args ...string) (string, error) {
	t.Helper()
	dir := "fixture-node"
	command := newSessionShowCommand(&dir, func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		file, err := sessiontranscript.OpenSession(home, os.Getuid(), harness, id)
		if err != nil {
			return nil, nil, err
		}
		reader, err := sessiontranscript.NewReader(harness, id, file)
		return reader, file.Close, err
	}, func(context.Context, string) (laneinventory.Report, error) {
		return laneinventory.Report{Panes: panes}, nil
	})
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(io.Discard)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

func showPanes(codexID string) []laneinventory.Pane {
	return []laneinventory.Pane{
		{Target: "%1", DeclaredSession: "claude-lane", Harness: "claude", ThreadID: showClaudeID},
		{Target: "%2", DeclaredSession: "codex-lane", Harness: "codex", ThreadID: codexID},
		{Target: "%3", DeclaredSession: "plain-shell"},
	}
}

func TestSessionShowPrintsLastFiftyTurnsOfBoundClaudeAndCodexLanes(t *testing.T) {
	home := showHome(t, "")
	panes := showPanes(os.Getenv("SHOW_CODEX_ID"))
	for lane, prefix := range map[string]string{"claude-lane": "claude-turn-", "codex-lane": "codex-turn-"} {
		out, err := showCommand(t, home, panes, lane, "--json")
		if err != nil {
			t.Fatalf("%s: %v", lane, err)
		}
		var res struct {
			Lane string `json:"lane"`
			Page struct {
				Turns []struct {
					Text string `json:"text"`
				} `json:"turns"`
				Cursor string `json:"cursor"`
			} `json:"page"`
			Index struct {
				LastTurnAt string `json:"last_turn_at"`
			} `json:"index"`
		}
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Page.Turns) != 50 || !strings.HasPrefix(res.Page.Turns[0].Text, prefix+"10") || !strings.HasPrefix(res.Page.Turns[49].Text, prefix+"59") || res.Page.Cursor == "" || res.Index.LastTurnAt == "" {
			t.Fatalf("%s: %d turns, first %q, cursor %q", lane, len(res.Page.Turns), res.Page.Turns[0].Text, res.Page.Cursor)
		}
		// The cursor reaches the remaining ten turns.
		more, err := showCommand(t, home, panes, lane, "--json", "--before", res.Page.Cursor)
		if err != nil || !strings.Contains(more, prefix+"09") || !strings.Contains(more, prefix+"00") || strings.Contains(more, prefix+"10") {
			t.Fatalf("%s older page: %v %.200s", lane, err, more)
		}
	}
	human, err := showCommand(t, home, panes, "claude-lane")
	if err != nil || !strings.Contains(human, "claude-turn-59") || !strings.Contains(human, "assistant:") || !strings.Contains(human, "--before") {
		t.Fatalf("human output: %v %.300s", err, human)
	}
}

func TestSessionShowLaneResolution(t *testing.T) {
	home := showHome(t, "")
	panes := append(showPanes(os.Getenv("SHOW_CODEX_ID")),
		laneinventory.Pane{Target: "%8", DeclaredSession: "dup", Harness: "claude", ThreadID: showClaudeID},
		laneinventory.Pane{Target: "%9", DeclaredSession: "dup", Harness: "codex", ThreadID: showCodexID})
	for _, c := range []struct {
		lane string
		want error
	}{{"nope", errLaneNotFound}, {"plain-shell", errLaneUnbound}, {"dup", errLaneAmbiguous}, {"", errLaneNotFound}} {
		if _, err := showCommand(t, home, panes, c.lane); !errors.Is(err, c.want) {
			t.Fatalf("%q: %v want %v", c.lane, err, c.want)
		}
	}
	// A pane target selects the lane too.
	if out, err := showCommand(t, home, panes, "%1"); err != nil || !strings.Contains(out, "claude-turn-59") {
		t.Fatalf("target lookup: %v", err)
	}
	// A bound session whose file is missing reports a fixed error with no path.
	missing := []laneinventory.Pane{{Target: "%5", DeclaredSession: "gone", Harness: "claude", ThreadID: "22222222-2222-4333-8444-555555555555"}}
	if _, err := showCommand(t, home, missing, "gone"); !errors.Is(err, errTranscriptRead) || strings.Contains(err.Error(), home) {
		t.Fatalf("missing transcript: %v", err)
	}
	if _, err := showCommand(t, home, panes, "claude-lane", "--before", "x", "--after", "y"); err == nil {
		t.Fatal("both cursors accepted")
	}
	if _, err := showCommand(t, home, panes, "claude-lane", "--before", "garbage"); !errors.Is(err, sessiontranscript.ErrCursor) {
		t.Fatalf("bad cursor: %v", err)
	}
}

func TestSessionShowWritesNoTranscriptTextToLogs(t *testing.T) {
	const sentinel = "PLANTED-TRANSCRIPT-SENTINEL"
	secret := "ghp_" + strings.Repeat("Zk3m", 9)
	// The package's test main already points the log home at a throwaway
	// fixture; close any open handle so the log is reopened there.
	_ = clilog.Close()
	t.Cleanup(func() { _ = clilog.Close() })
	oldDebug, oldStderr := debugMode, debugToStderr
	debugMode, debugToStderr = true, true
	t.Cleanup(func() { debugMode, debugToStderr = oldDebug, oldStderr })

	home := showHome(t, sentinel+" "+secret)
	panes := showPanes(os.Getenv("SHOW_CODEX_ID"))
	// Capture the console debug channel as well as the log file.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	realStderr := os.Stderr
	os.Stderr = w
	var results []string
	for _, args := range [][]string{{"claude-lane"}, {"codex-lane", "--json"}, {"claude-lane", "--before", "garbage"}, {"nope"}} {
		out, _ := showCommand(t, home, panes, args...)
		results = append(results, out)
	}
	// Force the failure branches that log: an inventory error and an open error.
	dir := "fixture-node"
	failing := newSessionShowCommand(&dir, func(string, string) (*sessiontranscript.Reader, func() error, error) {
		return nil, nil, errors.New(sentinel + " open failed at " + home)
	}, func(context.Context, string) (laneinventory.Report, error) {
		return laneinventory.Report{Panes: panes}, nil
	})
	failing.SetArgs([]string{"claude-lane"})
	failing.SetOut(io.Discard)
	failing.SetErr(io.Discard)
	if err := failing.Execute(); err == nil || strings.Contains(err.Error(), sentinel) {
		t.Fatalf("open failure: %v", err)
	}
	os.Stderr = realStderr
	w.Close()
	console, _ := io.ReadAll(r)
	_ = clilog.Close()

	logPath := clilog.Path()
	if !strings.HasPrefix(logPath, os.TempDir()) {
		t.Fatalf("log escaped the sandbox: %s", logPath)
	}
	file, _ := os.ReadFile(logPath)
	if !strings.Contains(string(console)+string(file), "sessions show") {
		t.Fatal("test did not exercise the logging path")
	}
	for _, sink := range []string{string(console), string(file)} {
		if strings.Contains(sink, sentinel) || strings.Contains(sink, "claude-turn") || strings.Contains(sink, "Zk3m") || strings.Contains(sink, home) {
			t.Fatalf("transcript text or path reached a log sink: %.400s", sink)
		}
	}
	// The planted secret is redacted from normal output, the sentinel is not.
	for _, out := range results[:2] {
		if strings.Contains(out, "Zk3m") || !strings.Contains(out, sentinel) {
			t.Fatalf("redaction or content wrong: %.300s", out)
		}
	}
}

func TestSessionShowTerminalOutputStripsControlCharacters(t *testing.T) {
	home := t.TempDir()
	writeShowFile(t, home, ".claude/projects/-w/"+showClaudeID+".jsonl", showLine(map[string]any{"type": "assistant", "timestamp": showStamp(1), "version": "2.1.332",
		"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "red\x1b[31m text\x07 bell ‮ rtl\nsecond line"}}}}))
	panes := []laneinventory.Pane{{Target: "%1", DeclaredSession: "l", Harness: "claude", ThreadID: showClaudeID}}
	out, err := showCommand(t, home, panes, "l")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"\x1b", "\x07", "‮"} {
		if strings.Contains(out, bad) {
			t.Fatalf("control character %q reached the terminal", bad)
		}
	}
	if !strings.Contains(out, "second line") {
		t.Fatal("text lost")
	}
}

func TestSessionShowIsRegisteredBesideFind(t *testing.T) {
	leaf, _, err := newDeclaredSessionsCommand(nil).Find([]string{"show"})
	if err != nil || leaf.Name() != "show" {
		t.Fatalf("show not wired: %v", err)
	}
	var _ *cobra.Command = leaf
}
