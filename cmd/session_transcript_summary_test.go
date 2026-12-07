//go:build linux || darwin

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
)

func TestTranscriptSummaryReadsOnlyTheNamedSession(t *testing.T) {
	const secret = "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGH"
	home := showHome(t, "tail "+secret)
	open := func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		file, err := sessiontranscript.OpenSession(home, os.Getuid(), harness, id)
		if err != nil {
			return nil, nil, err
		}
		reader, err := sessiontranscript.NewReader(harness, id, file)
		return reader, file.Close, err
	}
	got, err := transcriptSummary(open, nil)(context.Background(), "claude", showClaudeID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Turns != 60 || !got.TurnsExact || got.AdapterVersion != "claude/1" || got.Bytes <= 0 || got.LastTurnAt == "" {
		t.Fatalf("summary %+v", got)
	}
	if !strings.HasPrefix(got.Digest, "claude-turn-59") || strings.Contains(got.Digest, secret) || len([]rune(got.Digest)) > 280 {
		t.Fatalf("digest %q", got.Digest)
	}
	if _, err := transcriptSummary(open, nil)(context.Background(), "claude", "99999999-2222-4333-8444-555555555555"); err == nil {
		t.Fatal("a missing session produced a summary")
	}
}

// The LANE_INVENTORY job needs no Shell permission, but its digest is
// conversation text. The digest follows the live Shell permission at collect
// time; counts, times and the version tag do not.
func TestLaneInventoryDigestFollowsLiveShellPermission(t *testing.T) {
	home := showHome(t, "tail")
	open := func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		file, err := sessiontranscript.OpenSession(home, os.Getuid(), harness, id)
		if err != nil {
			return nil, nil, err
		}
		reader, err := sessiontranscript.NewReader(harness, id, file)
		return reader, file.Close, err
	}
	shell := false
	opts := nodeJobHandlerOpts{PermissionsDir: t.TempDir(), TranscriptOpen: open, ShellEnabled: func() bool { return shell }}
	collect := func(opts nodeJobHandlerOpts) laneinventory.Transcript {
		t.Helper()
		c := newJobLaneInventory(opts)
		c.Deps.UID = 1000
		c.Deps.Panes = func(context.Context) ([]laneinventory.RawPane, error) {
			return []laneinventory.RawPane{{Session: "lane", Window: "@1", Target: "%1", Command: "claude", Cwd: "/fixture", PID: 10, ServerPID: 9, TTY: "/dev/pts/1"}}, nil
		}
		c.Deps.Processes = func(context.Context) ([]laneinventory.Process, error) {
			return []laneinventory.Process{{PID: 10, Parent: 9, UID: 1000, TTY: "/dev/pts/1"}}, nil
		}
		c.Deps.Argv = func(context.Context, laneinventory.Process) ([]string, error) {
			return []string{"/usr/bin/claude", "--resume", showClaudeID}, nil
		}
		c.Deps.Declarations, c.Deps.Git, c.Deps.ThreadID = nil, nil, nil
		c.Deps.Capacity = func(context.Context) (laneinventory.Capacity, error) { return laneinventory.Capacity{}, nil }
		report, err := c.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		raw, err := laneinventory.Encode(report)
		if err != nil {
			t.Fatal(err)
		}
		var decoded struct {
			Panes []struct {
				Transcript laneinventory.Transcript `json:"transcript"`
			} `json:"panes"`
		}
		if json.Unmarshal(raw, &decoded) != nil || len(decoded.Panes) != 1 {
			t.Fatalf("report %s", raw)
		}
		if strings.Contains(string(raw), "claude-turn-59") != (decoded.Panes[0].Transcript.Digest != "") {
			t.Fatal("conversation text outside the digest field")
		}
		return decoded.Panes[0].Transcript
	}
	off := collect(opts)
	if !off.Available || off.Digest != "" || off.Turns != 60 || off.AdapterVersion != "claude/1" || off.LastTurnAt == "" || off.Bytes <= 0 {
		t.Fatalf("shell off: %+v", off)
	}
	shell = true
	on := collect(opts)
	if !on.Available || !strings.HasPrefix(on.Digest, "claude-turn-59") || on.Turns != 60 {
		t.Fatalf("shell on: %+v", on)
	}
	// The permission is read at collect time, not captured at construction.
	shell = false
	if again := collect(opts); again.Digest != "" {
		t.Fatalf("shell turned off again: %+v", again)
	}
	// An unwired permission counts as off.
	opts.ShellEnabled = nil
	if unwired := collect(opts); !unwired.Available || unwired.Digest != "" {
		t.Fatalf("unwired shell permission: %+v", unwired)
	}
}
