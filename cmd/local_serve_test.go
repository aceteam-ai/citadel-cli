//go:build !windows

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse"
	"github.com/aceteam-ai/citadel-cli/internal/localipc"
)

func shortStateDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "lsrv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// relayLines runs one harness connection (a `citadel local mcp` relay) to the
// serve endpoint and returns its responses by id.
func relayLines(t *testing.T, stateDir string, lines ...string) map[string]map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := localipc.Dial(ctx, stateDir)
	if err != nil {
		t.Fatalf("dial serve: %v", err)
	}
	var out bytes.Buffer
	if err := relayLocalMCP(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out, conn); err != nil {
		t.Fatalf("relay: %v", err)
	}
	got := map[string]map[string]any{}
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad response line %q: %v", l, err)
		}
		got[fmt.Sprint(m["id"])] = m
	}
	return got
}

// The S8 acceptance: a browser session started through one harness process is
// still there after that process exits and a new one connects.
func TestLocalServeSessionsSurviveHarnessRestart(t *testing.T) {
	stateDir := shortStateDir(t)
	rt := newLocalCobrowseRuntime(localCobrowseOptions{ownerDir: func() string { return stateDir }, browser: newCmdFakeBrowser(), policy: allowAllURLs})
	defer rt.close()
	if err := rt.svc.ClaimOwner(); err != nil {
		t.Fatalf("ClaimOwner: %v", err)
	}
	ln, err := localipc.Listen(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	tr := &recordingTransport{}
	tools := newLocalMCPTools(localMCPDeps{cobrowse: rt, workspaceDir: t.TempDir(), egressRelayConfigDir: t.TempDir})
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serveLocalMCP(ctx, ln, func(c net.Conn) *mcpBridge { return newLocalOnlyBridge(tools, rt, c, c, tr) })
	}()

	first := relayLines(t, stateDir,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"Test Harness","version":"1"}}}`,
		call(2, "local_cobrowse_start", map[string]any{"url": "http://fixture.test/", "goal": "demo"}),
	)
	if content, isErr := toolResult(t, first["2"]); isErr || !strings.Contains(firstText(content), `"session_id": "cb-1"`) {
		t.Fatalf("start: %v", first["2"])
	}

	// The first harness process is gone; a restarted one connects.
	second := relayLines(t, stateDir,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"Test Harness","version":"2"}}}`,
		call(2, "local_cobrowse_status", map[string]any{"session_id": "cb-1"}),
	)
	if content, isErr := toolResult(t, second["2"]); isErr || !strings.Contains(firstText(content), "cb-1") {
		t.Fatalf("the session should survive the harness restart: %v", second["2"])
	}
	if n := tr.calls.Load(); n != 0 {
		t.Fatalf("local serve attempted %d outbound HTTP request(s)", n)
	}

	stop()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
}

// A serve holds the owner lock from startup, so a second owner on the same
// account is refused before it could listen.
func TestLocalServeClaimsOwnerAtStartup(t *testing.T) {
	stateDir := shortStateDir(t)
	dir := func() string { return stateDir }
	a := newLocalCobrowseRuntime(localCobrowseOptions{ownerDir: dir, browser: newCmdFakeBrowser(), policy: allowAllURLs})
	defer a.close()
	if err := a.svc.ClaimOwner(); err != nil {
		t.Fatal(err)
	}
	if err := a.svc.ClaimOwner(); err != nil {
		t.Fatalf("ClaimOwner must be idempotent: %v", err)
	}
	b := newLocalCobrowseRuntime(localCobrowseOptions{ownerDir: dir, browser: newCmdFakeBrowser(), policy: allowAllURLs})
	defer b.close()
	var oe *localcobrowse.OwnerError
	if err := b.svc.ClaimOwner(); !errors.As(err, &oe) {
		t.Fatalf("second owner: want OwnerError, got %v", err)
	}
}

// The serve must never update or re-exec itself under live sessions: as a
// local-mode command the root pre-run skips the update check, and the serve
// has no other update path.
func TestLocalServeIsALocalModeCommand(t *testing.T) {
	if !isLocalModeCommand(localServeCmd) {
		t.Fatal("citadel local serve must skip the root pre-run's update check")
	}
}

func TestLocalMCPRunsInProcessWhenNoServe(t *testing.T) {
	stateDir := shortStateDir(t)
	old := localStateDir
	localStateDir = func() string { return stateDir }
	defer func() { localStateDir = old }()
	relayed, err := relayToLocalServe(strings.NewReader(""), io.Discard)
	if relayed || err != nil {
		t.Fatalf("no serve: want in-process fallback, got relayed=%v err=%v", relayed, err)
	}
}

func TestLocalMCPRefusesAForeignEndpoint(t *testing.T) {
	old := localIPCDial
	localIPCDial = func(context.Context, string) (net.Conn, error) {
		return nil, fmt.Errorf("%w: peer runs as another user", localipc.ErrNotOwner)
	}
	defer func() { localIPCDial = old }()
	relayed, err := relayToLocalServe(strings.NewReader(""), io.Discard)
	if relayed || !errors.Is(err, localipc.ErrNotOwner) {
		t.Fatalf("want a refusal (no in-process fallback), got relayed=%v err=%v", relayed, err)
	}
}

// An agent app that opts out of uploads must not lose the opt-out by being
// relayed to a serve started without it; the saved setting covers both.
func TestLocalMCPRefusesToRelayPastAnUploadOptOut(t *testing.T) {
	stateDir := shortStateDir(t)
	oldDir, oldDial := localStateDir, localIPCDial
	localStateDir = func() string { return stateDir }
	localIPCDial = func(context.Context, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, server); _ = server.Close() }()
		return client, nil
	}
	defer func() { localStateDir, localIPCDial = oldDir, oldDial }()

	t.Setenv("CITADEL_LOCAL_UPLOADS", "off")
	relayed, err := relayToLocalServe(strings.NewReader(""), io.Discard)
	if relayed || err == nil || !strings.Contains(err.Error(), "config uploads off") {
		t.Fatalf("want a refusal naming the saved setting, got relayed=%v err=%v", relayed, err)
	}
	if err := localcobrowse.WriteUploadSetting(stateDir, "off"); err != nil {
		t.Fatal(err)
	}
	if relayed, err := relayToLocalServe(strings.NewReader(""), io.Discard); !relayed || err != nil {
		t.Fatalf("saved setting off: want a relay, got relayed=%v err=%v", relayed, err)
	}
	t.Setenv("CITADEL_LOCAL_UPLOADS", "")
	if err := localcobrowse.WriteUploadSetting(stateDir, "on"); err != nil {
		t.Fatal(err)
	}
	if relayed, err := relayToLocalServe(strings.NewReader(""), io.Discard); !relayed || err != nil {
		t.Fatalf("no opt-out: want a relay, got relayed=%v err=%v", relayed, err)
	}
}

func TestRelayReportsAStoppedServe(t *testing.T) {
	client, server := net.Pipe()
	_ = server.Close()
	stdin, _ := io.Pipe() // the harness keeps stdin open
	done := make(chan error, 1)
	go func() { done <- relayLocalMCP(stdin, io.Discard, client) }()
	select {
	case err := <-done:
		if !errors.Is(err, errLocalServeGone) {
			t.Fatalf("want errLocalServeGone, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not notice the serve closing")
	}
}
