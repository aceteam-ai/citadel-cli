package platform

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A re-adopted browser lost its download policy with the previous worker's CDP
// connection, so adoption must arm it again and watch the new connection.
func TestAdoptionReArmsDownloadRouting(t *testing.T) {
	env := newAdoptEnv(t)
	base := trustedBaseDir(t)
	id := startOne(t, base)

	type call struct {
		port int
		dir  string
	}
	var calls []call
	failed := make(chan struct{})
	adoptDownloadRouting = func(proc *cobrowseProc, dir string) error {
		calls = append(calls, call{proc.debugPort, dir})
		proc.downloadFailed, proc.downloadStopped = failed, make(chan struct{})
		return nil
	}

	m2 := adoptMgr(base)
	if _, ok := m2.SessionStatus(id); !ok {
		t.Fatal("session was not re-adopted")
	}
	env.joinObserver(t, m2, id)
	if len(calls) != 1 || calls[0].port != 9001 || calls[0].dir != filepath.Join(base, id) {
		t.Fatalf("download routing was not re-armed on adoption: %+v", calls)
	}

	// The re-armed watcher fails closed like a fresh launch's.
	close(failed)
	deadline := time.After(2 * time.Second)
	for {
		m2.mu.Lock()
		_, present := m2.sessions[id]
		m2.mu.Unlock()
		if !present {
			return
		}
		select {
		case <-deadline:
			t.Fatal("adopted session stayed live after its download watcher failed")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestAdoptionRefusedWhenDownloadRoutingFails(t *testing.T) {
	env := newAdoptEnv(t)
	base := trustedBaseDir(t)
	id := startOne(t, base)
	env.routingErr = errors.New("cdp refused")

	m2 := adoptMgr(base)
	m2.Recover()
	m2.mu.Lock()
	_, adopted := m2.sessions[id]
	m2.mu.Unlock()
	if adopted {
		t.Fatal("a browser whose downloads could not be confined was adopted")
	}
	rec, err := loadRecord(m2.registryDir(), id)
	if err != nil || rec.State != RecordExpired || rec.EndedReason != endedReasonLost || rec.EndedDetail == "" {
		t.Fatalf("refused adoption must expire the record with a reason: %+v %v", rec, err)
	}
	env.mu.Lock()
	killed := slices.Clone(env.killed)
	env.mu.Unlock()
	if !slices.Contains(killed, 100001) {
		t.Fatalf("unconfined browser was left running: killed %v", killed)
	}
}

func TestRecoverContainerRefusedWhenDownloadRoutingFails(t *testing.T) {
	f := &fakeEngine{}
	m, reg, restore := containerManager(t, f)
	defer restore()
	if currentOwnerIdentity() == 0 {
		t.Skip("needs /proc")
	}
	adoptDownloadRouting = func(*cobrowseProc, string) error { return errors.New("cdp refused") }
	writeContainerRecord(t, m, reg, nil)
	m.recoverSessions()
	if len(m.sessions) != 0 {
		t.Fatal("a container browser whose downloads could not be confined was adopted")
	}
	rec, err := loadRecord(reg, testSID)
	if err != nil || rec.State != RecordExpired || rec.EndedReason == "" {
		t.Fatalf("refused adoption must expire the record with a reason: %+v %v", rec, err)
	}
	if f.has("rm", "-f", testCID) == 0 {
		t.Fatalf("the unconfined container must be removed: %v", f.calls)
	}
}
