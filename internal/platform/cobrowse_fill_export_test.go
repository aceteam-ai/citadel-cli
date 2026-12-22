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
