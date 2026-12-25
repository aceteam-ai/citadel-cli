package cobrowsestream

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
	"github.com/gorilla/websocket"
)

// fakeApprovalSession reports held-request presentations to the stream.
type fakeApprovalSession struct {
	*fakeSession
	amu      sync.Mutex
	effects  []effectguard.Approval
	attached bool
	reads    int
}

func (s *fakeApprovalSession) HeldEffectApprovals(id string) ([]effectguard.Approval, bool) {
	s.amu.Lock()
	defer s.amu.Unlock()
	s.reads++
	if !s.attached {
		return nil, false
	}
	return append([]effectguard.Approval(nil), s.effects...), true
}

func (s *fakeApprovalSession) set(attached bool, effects ...effectguard.Approval) {
	s.amu.Lock()
	defer s.amu.Unlock()
	s.attached, s.effects = attached, effects
}

func readHeldEffects(t *testing.T, conn *websocket.Conn) HeldEffectsMessage {
	t.Helper()
	for {
		var m HeldEffectsMessage
		if json.Unmarshal(readText(t, conn), &m) == nil && m.Type == HeldEffectsType {
			return m
		}
	}
}

// The attached viewer is shown what a held request would send, and is told
// when the last one is gone.
func TestHeldEffectsFrameReachesAttachedViewer(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeApprovalSession{fakeSession: &fakeSession{port: 9222, attachable: true}}
	facts := effectguard.RequestFacts{Method: "POST", URL: "https://example.com/apply?step=2", ResourceType: "Document", HasBody: true, TopLevel: true, TopLevelKnown: true, ContentType: "application/x-www-form-urlencoded"}
	approval := effectguard.BuildApproval(facts, []byte("name=Ada&password=hunter2"))
	approval.EffectID = strings.Repeat("ab", 16)
	sess.set(true, approval)
	ts := newHarness(t, sess, f)
	conn, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	m := readHeldEffects(t, conn)
	if len(m.Effects) != 1 {
		t.Fatalf("effects = %+v", m.Effects)
	}
	got := m.Effects[0]
	if got.EffectID != approval.EffectID || got.Path != "/apply" || len(got.Query) != 1 || got.Query[0].Value != "2" {
		t.Fatalf("effect = %+v", got)
	}
	if len(got.Fields) != 2 || got.Fields[0].Value != "Ada" || !got.Fields[1].Masked || got.Fields[1].Value != "" {
		t.Fatalf("fields = %+v", got.Fields)
	}
	sess.set(true)
	if m := readHeldEffects(t, conn); m.Effects == nil || len(m.Effects) != 0 {
		t.Fatalf("cleared list = %+v", m)
	}
}

// A session that refuses (no attached viewer in the manager) sends nothing.
func TestHeldEffectsFrameWithheldWithoutAttachedViewer(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	sess := &fakeApprovalSession{fakeSession: &fakeSession{port: 9222, attachable: true}}
	approval := effectguard.Approval{EffectID: strings.Repeat("cd", 16), Path: "/secret-path"}
	sess.set(false, approval)
	ts := newHarness(t, sess, f)
	conn, _, err := dialViewer(t, ts, "cb-1")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Wait for several polls, then prove no held_effects frame was written by
	// having the session attach and checking the first frame is the real one.
	deadline := time.Now().Add(5 * time.Second)
	for {
		sess.amu.Lock()
		n := sess.reads
		sess.amu.Unlock()
		if n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stream never polled for held effects")
		}
		time.Sleep(50 * time.Millisecond)
	}
	marker := effectguard.Approval{EffectID: strings.Repeat("ef", 16), Path: "/visible"}
	sess.set(true, marker)
	if m := readHeldEffects(t, conn); len(m.Effects) != 1 || m.Effects[0].EffectID != marker.EffectID {
		t.Fatalf("first frame = %+v", m)
	}
}

// Only the viewer stream adapter reads the approval presentation, so it cannot
// reach a job result, MCP tool or log through another path.
func TestOnlyTheViewerStreamReadsEffectApprovals(t *testing.T) {
	root := filepath.Join("..", "..")
	var callers []string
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
		if strings.Contains(src, ".HeldEffectApprovals(") || strings.Contains(src, ".Approvals(") {
			callers = append(callers, filepath.ToSlash(p))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(callers)
	want := []string{"../../internal/cobrowsestream/adapter.go", "../../internal/cobrowsestream/handler.go", "../../internal/platform/cobrowse_effect_guard.go"}
	if strings.Join(callers, ",") != strings.Join(want, ",") {
		t.Fatalf("held effect approvals are read from %v, want only %v", callers, want)
	}
}
