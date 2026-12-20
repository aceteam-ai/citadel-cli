package platform

import (
	"errors"
	"fmt"
)

var ErrEffectArmUnavailable = errors.New("session is not running in effect guard standby")

// ArmEffectGuard attaches interception to the exact running standby session.
// It keeps the browser and profile alive. Failure closes its network route and
// ends the session, so no caller can mistake a partial arm for coverage.
func (m *CobrowseSessionManager) ArmEffectGuard(id string, grantedSites map[string]struct{}) (CobrowseSessionStatus, error) {
	if len(grantedSites) == 0 {
		return CobrowseSessionStatus{}, fmt.Errorf("effect guard requires granted sites")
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
	s.mu.Lock()
	proc, proxy := s.proc, s.effectProxy
	if !s.effectStandby || s.effectWatcher != nil || proc == nil || proxy == nil ||
		(s.state != SessionRunning && s.state != SessionAttached) {
		s.mu.Unlock()
		return CobrowseSessionStatus{}, ErrEffectArmUnavailable
	}
	sites := make(map[string]struct{}, len(grantedSites))
	for site := range grantedSites {
		sites[site] = struct{}{}
	}
	s.effectWanted = true
	s.effectSites = sites
	s.mu.Unlock()

	proxy.HoldTraffic()
	w, err := startEffectWatcher(s, proc, proxy, func() { _ = m.Stop(id) })
	if err != nil {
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
	s.mu.Unlock()
	return s.status(), nil
}
