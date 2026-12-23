package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// sealClockProfile is a synthetic persistent profile that records when it was
// last sealed, standing in for the sealed blob's last-written time.
type sealClockProfile struct {
	lastSealed  time.Time
	failPersist int // number of Persist calls to fail
	persists    int
	closes      int
}

func (p *sealClockProfile) Materialize(string) error { return nil }
func (p *sealClockProfile) Persist(dir string) error {
	p.persists++
	if p.persists <= p.failPersist {
		return errors.New("synthetic seal failure")
	}
	if _, err := os.Stat(filepath.Join(dir, "Cookies")); err != nil {
		return err
	}
	p.lastSealed = time.Now()
	return nil
}
func (p *sealClockProfile) Close() error { p.closes++; return nil }

// lockMgr is a registry-backed manager whose once-only startup sweep has
// already run, as in production before any session exists.
func lockMgr(t *testing.T) *CobrowseSessionManager {
	t.Helper()
	m := adoptMgr(trustedBaseDir(t))
	m.Recover()
	return m
}

type lockFixture struct {
	sess  *cobrowseSession
	dir   string
	stops *int
}

func addLockSession(t *testing.T, m *CobrowseSessionManager, id string, enc SessionProfile) lockFixture {
	t.Helper()
	dir := filepath.Join(m.baseDir, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Cookies"), []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	stops := 0
	s := &cobrowseSession{id: id, profile: dir, state: SessionRunning, encProfile: enc, persistent: enc != nil,
		proc: &cobrowseProc{exited: exited, stop: func() error {
			stops++
			if stops == 1 {
				close(exited)
			}
			return nil
		}}}
	m.sessions[id] = s
	return lockFixture{sess: s, dir: dir, stops: &stops}
}

func TestLockProfilesSealsProfileSessionsAndLeavesThrowaway(t *testing.T) {
	m := lockMgr(t)
	before := time.Now().Add(-time.Hour)
	p1 := &sealClockProfile{lastSealed: before}
	p2 := &sealClockProfile{lastSealed: before}
	a := addLockSession(t, m, "cb-aa01", p1)
	b := addLockSession(t, m, "cb-bb02", p2)
	plain := addLockSession(t, m, "cb-cc03", nil)

	res := m.LockProfiles()
	if len(res.Locked) != 2 || res.Locked[0] != "cb-aa01" || res.Locked[1] != "cb-bb02" || len(res.Failed) != 0 {
		t.Fatalf("bad result: %+v", res)
	}
	for _, c := range []struct {
		f lockFixture
		p *sealClockProfile
	}{{a, p1}, {b, p2}} {
		if !c.p.lastSealed.After(before) || c.p.closes != 1 {
			t.Fatalf("%s not sealed: %+v", c.f.sess.id, c.p)
		}
		if _, err := os.Stat(c.f.dir); !os.IsNotExist(err) {
			t.Fatalf("%s working dir still present", c.f.sess.id)
		}
		if _, ok := m.sessions[c.f.sess.id]; ok {
			t.Fatalf("%s still in the session map", c.f.sess.id)
		}
		e, ok := m.EndedSession(c.f.sess.id)
		if !ok || e.Reason != EndedReasonLockAll || e.ProfileLockedAt == "" || e.ProfileLockedAt != e.At {
			t.Fatalf("%s ended status: %+v %v", c.f.sess.id, e, ok)
		}
	}
	if m.sessions["cb-cc03"] != plain.sess || *plain.stops != 0 {
		t.Fatal("throwaway session was touched")
	}
	if _, err := os.Stat(filepath.Join(plain.dir, "Cookies")); err != nil {
		t.Fatal("throwaway working dir removed")
	}

	// Safe to repeat: nothing left to lock, the throwaway still untouched.
	if again := m.LockProfiles(); len(again.Locked) != 0 || len(again.Failed) != 0 || *plain.stops != 0 {
		t.Fatalf("repeat: %+v", again)
	}
}

func TestLockProfilesNoneRunning(t *testing.T) {
	m := lockMgr(t)
	res := m.LockProfiles()
	if res.Locked == nil || res.Failed == nil || len(res.Locked) != 0 || len(res.Failed) != 0 {
		t.Fatalf("want empty non-nil lists: %+v", res)
	}
}

// A seal failure keeps the only plaintext copy and the session, reports it as
// failed, and a later call finishes the lock without stopping it twice.
func TestLockProfilesSealFailureKeepsPlaintextAndReportsFailed(t *testing.T) {
	m := lockMgr(t)
	p := &sealClockProfile{failPersist: 1}
	f := addLockSession(t, m, "cb-dd04", p)

	res := m.LockProfiles()
	if len(res.Locked) != 0 || len(res.Failed) != 1 || res.Failed[0].ID != "cb-dd04" || res.Failed[0].Error == "" {
		t.Fatalf("bad result: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "Cookies")); err != nil {
		t.Fatal("plaintext removed before a successful seal")
	}
	if m.sessions["cb-dd04"] != f.sess || f.sess.encProfile != p || p.closes != 0 {
		t.Fatal("failed seal lost custody of the session or its profile handle")
	}
	if _, ended := m.EndedSession("cb-dd04"); ended {
		t.Fatal("unsealed session recorded as locked")
	}

	res = m.LockProfiles()
	if len(res.Locked) != 1 || len(res.Failed) != 0 || *f.stops != 1 || p.persists != 2 {
		t.Fatalf("retry: %+v stops=%d persists=%d", res, *f.stops, p.persists)
	}
	if _, err := os.Stat(f.dir); !os.IsNotExist(err) {
		t.Fatal("working dir left after a successful retry")
	}
}

// A persistent session whose key this process no longer holds cannot be
// sealed, so it is reported and left alone rather than having its working
// copy removed.
func TestLockProfilesKeyLostLeavesSessionAlone(t *testing.T) {
	m := lockMgr(t)
	f := addLockSession(t, m, "cb-ee05", nil)
	f.sess.persistent = true

	res := m.LockProfiles()
	if len(res.Failed) != 1 || res.Failed[0].ID != "cb-ee05" || len(res.Locked) != 0 {
		t.Fatalf("bad result: %+v", res)
	}
	if *f.stops != 0 || m.sessions["cb-ee05"] != f.sess {
		t.Fatal("key-lost session was stopped")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "Cookies")); err != nil {
		t.Fatal("key-lost working copy removed")
	}
}
