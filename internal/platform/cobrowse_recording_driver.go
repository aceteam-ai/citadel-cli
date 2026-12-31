package platform

import (
	"context"
	"fmt"
)

// RecordingDriverLease binds a future capture source to the live AI driver.
// Its context is canceled under the same session lock used by handoff. The
// pause callback must only signal the recorder holdback and must not block.
type RecordingDriverLease struct {
	session      *cobrowseSession
	ctx          context.Context
	cancel       context.CancelFunc
	requestPause func()
}

func (l *RecordingDriverLease) Context() context.Context { return l.ctx }

func (l *RecordingDriverLease) revokeLocked() {
	l.requestPause()
	l.cancel()
}

// closeRecordingDriverLocked prevents a new lease and revokes the current one.
// The caller holds the session lock, including when removing it from a manager.
func (s *cobrowseSession) closeRecordingDriverLocked() {
	s.recordingClosed = true
	if l := s.recordingDriver; l != nil {
		s.recordingDriver = nil
		l.revokeLocked()
	}
}

// Release removes this exact lease. It is safe after handoff or viewer input.
func (l *RecordingDriverLease) Release() {
	if l == nil {
		return
	}
	s := l.session
	s.mu.Lock()
	if s.recordingDriver == l {
		s.recordingDriver = nil
		l.revokeLocked()
	}
	s.mu.Unlock()
}

// BindRecordingDriver atomically checks required_driver=ai and reserves the
// live driver. Handoff or viewer input revokes the reservation before a later
// capture attachment can publish a frame. The caller must Release it on stop.
func (m *CobrowseSessionManager) BindRecordingDriver(id string, required CobrowseDriver, requestPause func()) (*RecordingDriverLease, error) {
	if required != DriverAI || requestPause == nil {
		return nil, fmt.Errorf("recording requires required_driver=ai and a pause signal")
	}
	s, err := m.sessionForAction(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recordingClosed || s.proc == nil {
		return nil, ErrNotStarted
	}
	select {
	case <-s.proc.exited:
		return nil, ErrNotStarted
	default:
	}
	if s.explicitHandoff {
		return nil, ErrHandedOff
	}
	if s.recordingDriver != nil {
		return nil, fmt.Errorf("recording driver already bound")
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &RecordingDriverLease{session: s, ctx: ctx, cancel: cancel, requestPause: requestPause}
	s.recordingDriver = l
	return l, nil
}

// PauseRecordingForInput revokes capture even when the viewer was only
// observing. A later recording resume needs a fresh driver lease.
func (m *CobrowseSessionManager) PauseRecordingForInput(id string) {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	if l := s.recordingDriver; l != nil {
		s.recordingDriver = nil
		l.revokeLocked()
	}
	s.mu.Unlock()
}
