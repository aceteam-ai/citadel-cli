package platform

import "testing"

// FillFixture is a started session on a fake page that answers the edit and
// fill scripts, for dispatch tests in platform_test.
type FillFixture struct {
	Manager *CobrowseSessionManager
	ID      string
	// Steps lists the edit steps, fill scripts and inserts in order.
	Steps func() string
	// Dials counts WebSocket connections to the page.
	Dials func() int64
}

func NewFillFixture(t *testing.T) *FillFixture {
	t.Helper()
	ff, m, id := newFillFake(t)
	return &FillFixture{Manager: m, ID: id, Steps: ff.got, Dials: ff.dials.Load}
}

// RequestUnarmedEffectGuard marks the session as opted in to the effect guard
// while its request interceptor is not running.
func (f *FillFixture) RequestUnarmedEffectGuard(t *testing.T) {
	t.Helper()
	f.Manager.mu.Lock()
	s := f.Manager.sessions[f.ID]
	f.Manager.mu.Unlock()
	if s == nil {
		t.Fatal("fixture session is missing")
	}
	s.mu.Lock()
	s.effectWanted, s.effectWatcher = true, nil
	s.mu.Unlock()
}
