package platform

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func replaySession(t *testing.T) (*CobrowseSessionManager, string) {
	t.Helper()
	f := &fakeLauncher{}
	f.install(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Stop(st.ID) })
	return m, st.ID
}

func TestCobrowseActionReplayConcurrentClickAndConflict(t *testing.T) {
	m, id := replaySession(t)
	payload := map[string]string{"action": "click", "session_id": id, "action_id": "click-1", "selector": "#go"}
	var calls atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := m.RunActionOnce(id, "click-1", payload, func() ([]byte, error) {
				calls.Add(1)
				time.Sleep(20 * time.Millisecond)
				return []byte(`{"clicked":true}`), nil
			})
			if err != nil || string(out) != `{"clicked":true}` {
				t.Errorf("replay = %s, %v", out, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("click executed %d times", calls.Load())
	}
	changed := map[string]string{"action": "click", "session_id": id, "action_id": "click-1", "selector": "#other"}
	if _, err := m.RunActionOnce(id, "click-1", changed, func() ([]byte, error) { t.Fatal("conflicting click ran"); return nil, nil }); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("conflict = %v", err)
	}
	out, actionErr, found, pending, err := m.ActionResult(id, "click-1")
	if err != nil || actionErr != nil || !found || pending || string(out) != `{"clicked":true}` {
		t.Fatalf("lost-reply lookup = %s, %v, %v, %v, %v", out, actionErr, found, pending, err)
	}
}

func TestCobrowseActionReplaySessionScopeFailureAndEviction(t *testing.T) {
	m, id := replaySession(t)
	other, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Stop(other.ID) })
	failure := errors.New("click failed")
	payload := map[string]string{"action": "click", "session_id": id, "action_id": "failed"}
	_, err = m.RunActionOnce(id, "failed", payload, func() ([]byte, error) { return nil, failure })
	if !errors.Is(err, failure) {
		t.Fatalf("first failure = %v", err)
	}
	_, replayed := m.RunActionOnce(id, "failed", payload, func() ([]byte, error) { t.Fatal("failed click reran"); return nil, nil })
	if !errors.Is(replayed, failure) {
		t.Fatalf("replayed failure = %v", replayed)
	}
	_, cachedErr, found, pending, err := m.ActionResult(id, "failed")
	if err != nil || !errors.Is(cachedErr, failure) || !found || pending {
		t.Fatalf("terminal failure lookup = %v, found=%v pending=%v err=%v", cachedErr, found, pending, err)
	}
	_, _, found, _, err = m.ActionResult(other.ID, "failed")
	if err != nil || found {
		t.Fatalf("other session lookup found result: %v, %v", found, err)
	}
	for i := 0; i < cobrowseActionResultLimit; i++ {
		key := fmt.Sprintf("click-%d", i)
		_, err := m.RunActionOnce(id, key, map[string]string{"action": "click", "action_id": key}, func() ([]byte, error) { return []byte(`{}`), nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	_, _, found, _, err = m.ActionResult(id, "failed")
	if err != nil || found {
		t.Fatalf("evicted result found: %v, %v", found, err)
	}
	if ValidCobrowseActionID("bad/id") || ValidCobrowseActionID(strings.Repeat("x", 129)) || !ValidCobrowseActionID("click-1") {
		t.Fatal("action id validation failed")
	}
}
