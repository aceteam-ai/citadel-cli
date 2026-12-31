package platform

import (
	"errors"
	"fmt"
)

var ErrEffectArmUnavailable = errors.New("session is not running behind a verified effect guard proxy")

// ArmEffectGuard attaches interception to the exact running proxied session.
// It keeps the browser and profile alive. Failure after interception starts
// closes its network route and ends the session, so no partial arm is usable.
func (m *CobrowseSessionManager) ArmEffectGuard(id, approvalID string, grantedSites map[string]struct{}) (CobrowseSessionStatus, error) {
	if len(grantedSites) == 0 || approvalID == "" {
		return CobrowseSessionStatus{}, fmt.Errorf("effect guard requires approval and granted sites")
	}
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return CobrowseSessionStatus{}, ErrEffectArmUnavailable
	}
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	m.mu.Lock()
	current := m.sessions[id] == s
	m.mu.Unlock()
	if !current {
		return CobrowseSessionStatus{}, ErrEffectArmUnavailable
	}
	if !externalProtocolLaunchProven() {
		return CobrowseSessionStatus{}, ErrExternalProtocolProofRequired
	}
	s.mu.Lock()
	proc, proxy := s.proc, s.effectProxy
	if !s.effectStandby || !s.downloadDeny || !s.quietLaunch || (hostBlocksExternalProtocols && !s.noExternalProtocols) ||
		s.effectWatcher != nil || proc == nil || proxy == nil ||
		(s.state != SessionRunning && s.state != SessionAttached) {
		s.mu.Unlock()
		return CobrowseSessionStatus{}, ErrEffectArmUnavailable
	}
	sites := make(map[string]struct{}, len(grantedSites))
	for site := range grantedSites {
		sites[site] = struct{}{}
	}
	s.effectWanted = true
	s.effectApprovalID = approvalID
	s.effectSites = sites
	s.mu.Unlock()

	// Every failure below returns only after the proxy has stopped accepting.
	// Closing the watcher is not enough: that returns at once when another
	// goroutine is already closing it.
	armed := false
	defer func() {
		if !armed {
			proxy.Close()
		}
	}()
	var w *effectWatcher
	err := proxy.HoldTraffic()
	if err == nil {
		w, err = startEffectWatcher(s, proc, proxy, func() { _ = m.Stop(id) })
	}
	if err != nil {
		// Close the route before the browser starts to shut down.
		proxy.Close()
		go m.Stop(id)
		return CobrowseSessionStatus{}, err
	}
	m.mu.Lock()
	current = m.sessions[id] == s
	m.mu.Unlock()
	if !current {
		w.Close()
		return CobrowseSessionStatus{}, ErrEffectArmUnavailable
	}
	s.mu.Lock()
	if s.proc != proc || (s.state != SessionRunning && s.state != SessionAttached) {
		s.mu.Unlock()
		w.Close()
		return CobrowseSessionStatus{}, ErrEffectArmUnavailable
	}
	s.effectWatcher = w
	armed = true
	s.mu.Unlock()
	return s.status(), nil
}
