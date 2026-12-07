//go:build linux || darwin

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// piFixtureHome places the synthetic pi session fixture (shaped like pi v1.7.0,
// see testdata/pi/SOURCE.txt) where pi keeps sessions, beside the credential
// files that live in the same directory and must never be opened.
func piFixtureHome(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("../internal/sessiontranscript/testdata/pi/session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	writeShowFile(t, home, ".pi/agent/sessions/--work-app--/2026-12-01T10-00-00-000Z_"+showClaudeID+".jsonl", string(body))
	for _, rel := range []string{".pi/agent/auth.json", ".pi/agent/mcp-auth.json", ".pi/agent/models.json", ".pi/agent/settings.json"} {
		writeShowFile(t, home, rel, `{"key":"PLANTED-CRED"}`)
		if err := os.Chmod(home+"/"+rel, 0); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func TestSessionShowPrintsABoundPiLane(t *testing.T) {
	home := piFixtureHome(t)
	panes := []laneinventory.Pane{
		{Target: "%1", DeclaredSession: "pi-lane", Harness: "pi", ThreadID: showClaudeID},
		{Target: "%2", DeclaredSession: "pi-unbound", Harness: "pi"},
	}
	out, err := showCommand(t, home, panes, "pi-lane")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pi session " + showClaudeID, "user: What does main.go do?", "assistant: I will read main.go.", "assistant: It declares package main.", "user: Thanks, now add a test."} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	for _, banned := range []string{"REASONING-SENTINEL", "SIGNATURE-SENTINEL", "SYSTEM-PROMPT-SENTINEL", "DETAILS-SENTINEL", "EXTENSION-MESSAGE-SENTINEL", "COMPACTION-SUMMARY-SENTINEL", "IMAGE-DATA-SENTINEL", "PLANTED-CRED"} {
		if strings.Contains(out, banned) {
			t.Fatalf("output contains %q:\n%s", banned, out)
		}
	}
	raw, err := showCommand(t, home, panes, "pi-lane", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Page struct {
			Harness        string `json:"harness"`
			AdapterVersion string `json:"adapter_version"`
			Degraded       bool   `json:"degraded"`
			Turns          []struct {
				Role string `json:"role"`
			} `json:"turns"`
		} `json:"page"`
		Index struct {
			Harness string `json:"harness"`
			Turns   int    `json:"turns"`
		} `json:"index"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatal(err)
	}
	if res.Page.Harness != "pi" || res.Page.AdapterVersion != "pi/1" || res.Page.Degraded || len(res.Page.Turns) != 7 || res.Index.Harness != "pi" || res.Index.Turns != 7 {
		t.Fatalf("result %s", raw)
	}
	if _, err := showCommand(t, home, panes, "pi-unbound"); !errors.Is(err, errLaneUnbound) {
		t.Fatalf("unbound pi lane: %v", err)
	}
}

// The lane inventory's resolver and the reader meet at one session: a pane
// observed running pi resolves to the fixture, and an observation that names a
// credential file instead of a session id resolves to nothing.
func TestPiLaneResolvesToTheFixtureThroughTheJobResolver(t *testing.T) {
	home := piFixtureHome(t)
	report := laneinventory.Report{Panes: []laneinventory.Pane{
		{Target: "%1", PanePID: 100, ServerPID: 9, Harness: "pi", ThreadID: strings.ToUpper(showClaudeID), HarnessPIDs: []int32{101}},
		{Target: "%2", PanePID: 200, ServerPID: 9, Harness: "pi", ThreadID: "auth", HarnessPIDs: []int32{201}},
	}}
	resolve := newTranscriptResolver(func(context.Context) (laneinventory.Report, error) { return report, nil })
	harness, id, err := resolve(context.Background(), "100", "9", "101")
	if err != nil || harness != "pi" || id != showClaudeID {
		t.Fatalf("resolved %s %s %v", harness, id, err)
	}
	reader, closeReader, err := sessiontranscript.OpenReader(home, os.Getuid(), harness, id)
	if err != nil {
		t.Fatal(err)
	}
	defer closeReader()
	page, err := reader.Tail(context.Background())
	if err != nil || len(page.Turns) != 7 || page.AdapterVersion != "pi/1" {
		t.Fatalf("page %+v %v", page, err)
	}
	if _, _, err := resolve(context.Background(), "200", "9", "201"); !errors.Is(err, worker.ErrSessionUnbound) {
		t.Fatalf("a credential-looking thread id resolved: %v", err)
	}
}

func TestTranscriptSummaryReadsAPiLane(t *testing.T) {
	home := piFixtureHome(t)
	open := func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		return sessiontranscript.OpenReader(home, os.Getuid(), harness, id)
	}
	got, err := transcriptSummary(open, nil)(context.Background(), "pi", showClaudeID)
	if err != nil || got.AdapterVersion != "pi/1" || got.Turns != 7 || !got.TurnsExact || got.Digest != "Thanks, now add a test." {
		t.Fatalf("summary %+v %v", got, err)
	}
}
