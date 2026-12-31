// internal/platform/cobrowse_lock_profiles.go
//
// Lock every saved browser profile on this node in one action (citadel-cli#2596).
// See the persistent-profile rules in the cobrowse_session.go package doc.
package platform

import (
	"errors"
	"log"
	"sort"
)

// EndedReasonLockAll is the end reason of a session stopped by LockProfiles.
const EndedReasonLockAll = "lock_all"

const lockAllEndedDetail = "saved browser profiles on this node were locked; unlock the profile to start again"

// errLockSessionGone marks a session another stop removed while LockProfiles ran.
var errLockSessionGone = errors.New("session already stopped")

// errProfileKeyUnavailable marks a profile session whose unlocked key this
// process no longer holds, so it cannot be sealed. It is left untouched: the
// plaintext working copy is never removed without a successful seal.
var errProfileKeyUnavailable = errors.New("profile key unavailable; the session was left running")

// ProfileLockFailure names one profile session LockProfiles could not lock.
// Error is fixed text, never a path or profile content.
type ProfileLockFailure struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// ProfileLockResult is what LockProfiles did. Locked lists the session ids that
// were sealed and removed; Failed lists those still holding a working copy.
type ProfileLockResult struct {
	Locked []string             `json:"locked"`
	Failed []ProfileLockFailure `json:"failed"`
}

// LockProfiles stops every running session that holds a persistent (saved)
// profile and seals it. Throwaway sessions are untouched. Suspended profile
// sessions are not in the session map: they are already sealed and stay
// suspended. It needs no secret and is safe to repeat.
//
// Each session goes through the custody stop (recoveryStop), which applies
// teardown's sealing rules but keeps the session, its process handle, its
// unlocked profile and its plaintext working copy whenever stopping, sealing
// or removal fails. So the only plaintext copy is never deleted before a
// successful seal, and a later call retries only the stages left. A locked
// session is recorded as ended with EndedReasonLockAll.
func (m *CobrowseSessionManager) LockProfiles() ProfileLockResult {
	m.mu.Lock()
	var targets []*cobrowseSession
	for _, s := range m.sessions {
		s.mu.Lock()
		profile := s.persistent || s.encProfile != nil
		s.mu.Unlock()
		if profile {
			targets = append(targets, s)
		}
	}
	m.mu.Unlock()
	sort.Slice(targets, func(i, j int) bool { return targets[i].id < targets[j].id })

	res := ProfileLockResult{Locked: []string{}, Failed: []ProfileLockFailure{}}
	for _, s := range targets {
		err := m.lockProfileSession(s)
		if errors.Is(err, errLockSessionGone) {
			// Another stop ended it first and keeps its own end reason.
			continue
		}
		if err != nil {
			log.Printf("[cobrowse] lock_profiles: session %s not locked: %v", s.id, err)
			res.Failed = append(res.Failed, ProfileLockFailure{ID: s.id, Error: err.Error()})
			continue
		}
		m.recordEnded(s.id, EndedReasonLockAll, lockAllEndedDetail)
		res.Locked = append(res.Locked, s.id)
	}
	return res
}

// lockProfileSession runs the custody stop for one profile session and drops
// it from the map only once that stop is confirmed.
func (m *CobrowseSessionManager) lockProfileSession(s *cobrowseSession) error {
	s.mu.Lock()
	keyLost := s.encProfile == nil
	s.mu.Unlock()
	if keyLost {
		// A re-adopted persistent session lost its key; removing its working
		// copy would destroy state that was never sealed.
		return errProfileKeyUnavailable
	}
	if recoveryScopedID(s.id) {
		confirmed, err := m.stopRecoveryCustody(s.id)
		if err != nil {
			return err
		}
		if !confirmed {
			return errRecoveryStopUnconfirmed
		}
		releaseLockedSession(s)
		return nil
	}
	confirmed, err := s.recoveryStop()
	m.mu.Lock()
	present := m.sessions[s.id] == s
	if confirmed && present {
		delete(m.sessions, s.id)
	}
	m.mu.Unlock()
	switch {
	case !present:
		return errLockSessionGone
	case err != nil:
		return err
	case !confirmed:
		return errRecoveryStopUnconfirmed
	}
	releaseLockedSession(s)
	return nil
}

// releaseLockedSession runs the manual stop's teardown on a session whose
// custody stop already stopped the browser, sealed and closed the profile and
// removed the working dir. Teardown then releases what the custody stop does
// not own (viewport and effect watchers, the chooser watch, staging), so a
// locked session ends like a manually stopped one.
func releaseLockedSession(s *cobrowseSession) {
	if err := s.teardown(); err != nil {
		log.Printf("[cobrowse] lock_profiles: session %s release: %v", s.id, err)
	}
}
