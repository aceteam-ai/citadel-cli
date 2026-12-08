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

// qwenFixtureHome places the synthetic Qwen Code session fixture (shaped like
// qwen-code v0.29.5, see testdata/qwen/SOURCE.txt) where Qwen Code keeps chats.
func qwenFixtureHome(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile("../internal/sessiontranscript/testdata/qwen/session.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	writeShowFile(t, home, ".qwen/projects/-work-app/chats/"+showClaudeID+".jsonl", string(body))
	// Files that live beside the chat and must never be opened.
	writeShowFile(t, home, ".qwen/oauth_creds.json", `{"access_token":"PLANTED-CRED"}`)
	writeShowFile(t, home, ".qwen/projects/-work-app/chats/"+showClaudeID+".runtime.json", `{"pid":1}`)
	return home
}

func TestSessionShowPrintsABoundQwenLane(t *testing.T) {
	home := qwenFixtureHome(t)
	panes := []laneinventory.Pane{
		{Target: "%1", DeclaredSession: "qwen-lane", Harness: "qwen", ThreadID: showClaudeID},
		{Target: "%2", DeclaredSession: "qwen-unbound", Harness: "qwen"},
	}
	out, err := showCommand(t, home, panes, "qwen-lane")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"qwen session " + showClaudeID, "user: What does main.go do?", "assistant: I will read main.go.", "tool: call: read_file", "tool: result (29 bytes)", "assistant: It defines an empty main function.", "user: Thanks, now add a test."} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	for _, banned := range []string{"REASONING-SENTINEL", "RESULT-DISPLAY-SENTINEL", "NOTIFICATION-SENTINEL", "SIDECHAIN-SENTINEL", "PLANTED-CRED", "TITLE-SENTINEL"} {
		if strings.Contains(out, banned) {
			t.Fatalf("output contains %q:\n%s", banned, out)
		}
	}
	raw, err := showCommand(t, home, panes, "qwen-lane", "--json")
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
	if res.Page.Harness != "qwen" || res.Page.AdapterVersion != "qwen/1" || res.Page.Degraded || len(res.Page.Turns) != 5 || res.Index.Harness != "qwen" || res.Index.Turns != 5 {
		t.Fatalf("result %s", raw)
	}
	if _, err := showCommand(t, home, panes, "qwen-unbound"); !errors.Is(err, errLaneUnbound) {
		t.Fatalf("unbound qwen lane: %v", err)
	}
}

// The lane inventory's resolver and the reader meet at one session: a pane
// observed running Qwen Code resolves to the fixture, and an observation that
// names a credential file instead of a session id resolves to nothing.
func TestQwenLaneResolvesToTheFixtureThroughTheJobResolver(t *testing.T) {
	home := qwenFixtureHome(t)
	report := laneinventory.Report{Panes: []laneinventory.Pane{
		{Target: "%1", PanePID: 100, ServerPID: 9, Harness: "qwen", ThreadID: strings.ToUpper(showClaudeID), HarnessPIDs: []int32{101}},
		{Target: "%2", PanePID: 200, ServerPID: 9, Harness: "qwen", ThreadID: "oauth_creds", HarnessPIDs: []int32{201}},
	}}
	resolve := newTranscriptResolver(func(context.Context) (laneinventory.Report, error) { return report, nil })
	harness, id, err := resolve(context.Background(), "100", "9", "101")
	if err != nil || harness != "qwen" || id != showClaudeID {
		t.Fatalf("resolved %s %s %v", harness, id, err)
	}
	file, err := sessiontranscript.OpenSession(home, os.Getuid(), harness, id)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := sessiontranscript.NewReader(harness, id, file)
	if err != nil {
		t.Fatal(err)
	}
	page, err := reader.Tail(context.Background())
	if err != nil || len(page.Turns) != 5 || page.AdapterVersion != "qwen/1" {
		t.Fatalf("page %+v %v", page, err)
	}
	if _, _, err := resolve(context.Background(), "200", "9", "201"); !errors.Is(err, worker.ErrSessionUnbound) {
		t.Fatalf("a credential-looking thread id resolved: %v", err)
	}
}

func TestTranscriptSummaryReadsAQwenLane(t *testing.T) {
	home := qwenFixtureHome(t)
	open := func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		file, err := sessiontranscript.OpenSession(home, os.Getuid(), harness, id)
		if err != nil {
			return nil, nil, err
		}
		reader, err := sessiontranscript.NewReader(harness, id, file)
		return reader, file.Close, err
	}
	got, err := transcriptSummary(open, nil)(context.Background(), "qwen", showClaudeID)
	if err != nil || got.AdapterVersion != "qwen/1" || got.Turns != 5 || !got.TurnsExact || got.Digest != "Thanks, now add a test." {
		t.Fatalf("summary %+v %v", got, err)
	}
}
