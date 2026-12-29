package platform

import (
	"errors"
	"strings"
)

// Browser runtime states reported on the heartbeat (citadel-cli#1766, C8).
// The set is closed: an engine error never reaches the heartbeat as text.
const (
	// BrowserRuntimeNotConfigured: this release pins no browser-runtime image,
	// or no container engine is wired, so node sessions run on the host.
	BrowserRuntimeNotConfigured = "not_configured"
	// BrowserRuntimeImageAbsent: the engine answers but the pinned image is not
	// present yet; the first container session will pull it.
	BrowserRuntimeImageAbsent = "image_absent"
	// BrowserRuntimeUnavailable: the engine is unreachable or the image cannot
	// be used (wrong contract, no sandbox marker, wrong platform, root uid).
	BrowserRuntimeUnavailable = "unavailable"
	// BrowserRuntimeReady: node-wide sessions run in containers now.
	BrowserRuntimeReady = "ready"
)

// BrowserRuntimeStatus is the node's browser runtime as the heartbeat reports
// it: a state, the pinned image digest and the shared slot counts. Counts and
// states only.
type BrowserRuntimeStatus struct {
	State       string
	ImageDigest string
	SlotsTotal  int
	SlotsInUse  int
}

// BrowserRuntimeSnapshot reads the node's browser runtime. It never pulls: the
// health check is the discovery one, cached by the runner. The slot counts are
// those of the node-wide session manager, shared by every session purpose.
func BrowserRuntimeSnapshot() BrowserRuntimeStatus {
	return browserRuntimeSnapshot(browserSelector, GetCobrowseSessionManager())
}

func browserRuntimeSnapshot(s *selectingRunner, m *CobrowseSessionManager) BrowserRuntimeStatus {
	st := BrowserRuntimeStatus{State: BrowserRuntimeNotConfigured}
	if c := s.cr(); c != nil {
		st.State = browserRuntimeState(c.healthy(false))
		st.ImageDigest = imageDigest(c.image)
	}
	st.SlotsTotal, st.SlotsInUse = m.slotUsage()
	return st
}

// browserRuntimeState maps a discovery health result to the closed state set.
func browserRuntimeState(err error) string {
	switch {
	case err == nil:
		return BrowserRuntimeReady
	case errors.Is(err, errContainerImageUnknown):
		return BrowserRuntimeImageAbsent
	default:
		return BrowserRuntimeUnavailable
	}
}

// imageDigest returns the digest part of a digest-pinned ref, or "" when the
// ref carries none (healthy refuses such a ref anyway).
func imageDigest(ref string) string {
	if i := strings.LastIndex(ref, "@"); i >= 0 {
		return ref[i+1:]
	}
	return ""
}

// slotUsage returns the session cap and the sessions currently held.
func (m *CobrowseSessionManager) slotUsage() (total, inUse int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.maxSessions, len(m.sessions)
}
