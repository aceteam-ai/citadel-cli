package cobrowsestream

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
)

// fakeEffectSession is an EffectDecisionSession over fakeSession.
type fakeEffectSession struct {
	*fakeSession
	emu       sync.Mutex
	decisions []string
	reason    string
}

func (s *fakeEffectSession) DecideHeldEffect(id, effectID string, allow bool) string {
	s.emu.Lock()
	defer s.emu.Unlock()
	d := "deny"
	if allow {
		d = "allow"
	}
	s.decisions = append(s.decisions, effectID+":"+d)
	return s.reason
}

func (s *fakeEffectSession) calls() []string {
	s.emu.Lock()
	defer s.emu.Unlock()
	return append([]string(nil), s.decisions...)
}

func readEffectResult(t *testing.T, conn *websocket.Conn) EffectDecisionResult {
	t.Helper()
	for {
		var r EffectDecisionResult
		if json.Unmarshal(readText(t, conn), &r) == nil && r.Type == EffectDecisionResultType {
			return r
		}
	}
}

func sendEffectDecision(t *testing.T, conn *websocket.Conn, effectID, decision string) {
	t.Helper()
	b, _ := json.Marshal(InputMessage{Type: InputTypeEffectDecision, EffectID: effectID, Decision: decision})
	if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
		t.Fatal(err)
	}
}

// The attached viewer answers a held request while the agent still drives:
// the decision does not need control, only the viewer connection.
func TestEffectDecisionFromAttachedViewer(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeEffectSession{fakeSession: &fakeSession{port: 9222, attachable: true}}
	ts := newHarness(t, sess, f)
	conn, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	id := strings.Repeat("ab", 16)
	sendEffectDecision(t, conn, id, "allow")
	if r := readEffectResult(t, conn); !r.OK || r.EffectID != id || r.Decision != "allow" {
		t.Fatalf("result = %+v", r)
	}
	sess.emu.Lock()
	sess.reason = "unknown_effect"
	sess.emu.Unlock()
	sendEffectDecision(t, conn, id, "deny")
	if r := readEffectResult(t, conn); r.OK || r.Error != "unknown_effect" || r.EffectID != "" {
		t.Fatalf("refused result = %+v", r)
	}
	if got := sess.calls(); len(got) != 2 || got[0] != id+":allow" || got[1] != id+":deny" {
		t.Fatalf("decisions = %v", got)
	}
}

// A session that does not offer decisions answers unsupported.
func TestEffectDecisionUnsupportedSession(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	ts := newHarness(t, &fakeSession{port: 9222, attachable: true}, f)
	conn, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sendEffectDecision(t, conn, strings.Repeat("0", 32), "deny")
	if r := readEffectResult(t, conn); r.OK || r.Error != "unsupported" {
		t.Fatalf("result = %+v", r)
	}
}

func TestParseEffectDecisionInput(t *testing.T) {
	ok := `{"type":"effect_decision","effect_id":"` + strings.Repeat("0f", 16) + `","decision":"allow"}`
	if _, valid := parseInputMessage([]byte(ok)); !valid {
		t.Fatal("valid decision refused")
	}
	for _, bad := range []string{
		`{"type":"effect_decision","effect_id":"` + strings.Repeat("0f", 16) + `","decision":"maybe"}`,
		`{"type":"effect_decision","effect_id":"` + strings.Repeat("0F", 16) + `","decision":"allow"}`,
		`{"type":"effect_decision","effect_id":"abc","decision":"deny"}`,
		`{"type":"effect_decision","decision":"deny"}`,
	} {
		if _, valid := parseInputMessage([]byte(bad)); valid {
			t.Fatalf("accepted %s", bad)
		}
	}
}

// The viewer stream is the only route that releases a held effect: no job
// handler, MCP tool or other package calls HumanDecideEffect, and the stream
// interface is named only in this package's stream files.
func TestOnlyTheViewerStreamDecidesEffects(t *testing.T) {
	root := filepath.Join("..", "..")
	var callers, streamSide []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if n := info.Name(); n == ".git" || n == "node_modules" || n == ".claude" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		src := string(b)
		if strings.Contains(src, "HumanDecideEffect(") || strings.Contains(src, "table.Decide(") {
			callers = append(callers, filepath.ToSlash(p))
		}
		if strings.Contains(src, "DecideHeldEffect(") || strings.Contains(src, "EffectDecisionSession") {
			streamSide = append(streamSide, filepath.ToSlash(p))
		}
		if strings.Contains(src, "COBROWSE_EFFECT_DECISION") {
			t.Errorf("%s names a job type that could resolve a held effect", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(callers)
	sort.Strings(streamSide)
	want := []string{"../../internal/cobrowsestream/adapter.go", "../../internal/platform/cobrowse_effect_guard.go"}
	if strings.Join(callers, ",") != strings.Join(want, ",") {
		t.Fatalf("held effect decisions are reached from %v, want only %v", callers, want)
	}
	wantStream := []string{"../../internal/cobrowsestream/adapter.go", "../../internal/cobrowsestream/handler.go", "../../internal/cobrowsestream/server.go"}
	if strings.Join(streamSide, ",") != strings.Join(wantStream, ",") {
		t.Fatalf("the stream decision interface is referenced from %v, want only %v", streamSide, wantStream)
	}
}
