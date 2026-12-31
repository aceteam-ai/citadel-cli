package platform

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRecordingDriverLeaseHandoffAndViewerInput(t *testing.T) {
	f := &fakeLauncher{}
	f.install(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(st.ID)
	if _, err := m.BindRecordingDriver(st.ID, DriverHuman, func() {}); err == nil {
		t.Fatal("accepted a non-AI required driver")
	}
	var pauses atomic.Int32
	lease, err := m.BindRecordingDriver(st.ID, DriverAI, func() { pauses.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lease.Context().Done():
	default:
		t.Fatal("handoff left the recorder driver lease live")
	}
	if pauses.Load() != 1 {
		t.Fatalf("handoff signaled %d pauses", pauses.Load())
	}
	if _, err := m.BindRecordingDriver(st.ID, DriverAI, func() {}); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("bound recorder to human driver: %v", err)
	}
	if _, err := m.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	lease, err = m.BindRecordingDriver(st.ID, DriverAI, func() { pauses.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	m.PauseRecordingForInput(st.ID)
	select {
	case <-lease.Context().Done():
	default:
		t.Fatal("viewer input left the recorder driver lease live")
	}
	if pauses.Load() != 2 {
		t.Fatalf("viewer input signaled %d pauses", pauses.Load())
	}
	lease.Release()
	lease, err = m.BindRecordingDriver(st.ID, DriverAI, func() { pauses.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(st.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lease.Context().Done():
	default:
		t.Fatal("session stop left the recorder driver lease live")
	}
}

func TestRecordingDriverLeaseHandoffRace(t *testing.T) {
	f := &fakeLauncher{}
	f.install(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(st.ID)
	for i := 0; i < 30; i++ {
		if _, err := m.Resume(st.ID); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		var lease *RecordingDriverLease
		var bindErr, handoffErr error
		go func() {
			defer wg.Done()
			lease, bindErr = m.BindRecordingDriver(st.ID, DriverAI, func() {})
		}()
		go func() {
			defer wg.Done()
			_, handoffErr = m.Handoff(st.ID)
		}()
		wg.Wait()
		if handoffErr != nil || (bindErr != nil && !errors.Is(bindErr, ErrHandedOff)) {
			t.Fatalf("race %d: bind=%v handoff=%v", i, bindErr, handoffErr)
		}
		if lease != nil {
			select {
			case <-lease.Context().Done():
			default:
				t.Fatalf("race %d left lease live after handoff", i)
			}
			lease.Release()
		}
	}
}

func TestRecordingDriverLeaseRecoveryStopPaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*testing.T, *CobrowseSessionManager, string)
	}{
		{"stop", func(t *testing.T, m *CobrowseSessionManager, id string) {
			if err := m.Stop(id); err == nil {
				t.Fatal("unconfirmed browser stop was reported as complete")
			}
		}},
		{"stop_all", func(t *testing.T, m *CobrowseSessionManager, _ string) {
			if err := m.StopAll(); err == nil {
				t.Fatal("unconfirmed browser stop was reported as complete")
			}
		}},
		{"lock_profiles", func(t *testing.T, m *CobrowseSessionManager, id string) {
			result := m.LockProfiles()
			if len(result.Failed) != 1 || result.Failed[0].ID != id {
				t.Fatalf("unconfirmed profile lock = %+v", result)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newCobrowseSessionManager(trustedBaseDir(t), 8)
			id := "cb-0123456789abcdef0123456789abcdef"
			s := &cobrowseSession{id: id, state: SessionRunning}
			if tc.name == "lock_profiles" {
				s.encProfile = &sealClockProfile{}
				s.persistent = true
			}
			m.sessions[id] = s
			var pauses atomic.Int32
			var lease *RecordingDriverLease
			stops := 0
			s.proc = &cobrowseProc{exited: make(chan struct{}), stop: func() error {
				stops++
				select {
				case <-lease.Context().Done():
				default:
					t.Error("browser stop ran before the recording lease was revoked")
				}
				if pauses.Load() != 1 {
					t.Errorf("browser stop saw %d pause signals, want 1", pauses.Load())
				}
				return errors.New("synthetic stop failure")
			}}
			var err error
			lease, err = m.BindRecordingDriver(id, DriverAI, func() { pauses.Add(1) })
			if err != nil {
				t.Fatal(err)
			}
			tc.stop(t, m, id)
			if _, err := m.BindRecordingDriver(id, DriverAI, func() {}); !errors.Is(err, ErrNotStarted) {
				t.Fatalf("rebound recorder after unconfirmed stop: %v", err)
			}
			if stops != 1 || pauses.Load() != 1 || s.recordingDriver != nil {
				t.Fatalf("recovery stop left recorder active: stops=%d pauses=%d lease=%v", stops, pauses.Load(), s.recordingDriver)
			}
			select {
			case <-lease.Context().Done():
			default:
				t.Fatal("recovery stop left the recording context live")
			}
		})
	}
}

func TestRecordingDriverCannotBindDuringRecoveryStop(t *testing.T) {
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	id := "cb-0123456789abcdef0123456789abcdef"
	s := &cobrowseSession{id: id, state: SessionRunning}
	m.sessions[id] = s
	stopStarted := make(chan struct{})
	finishStop := make(chan struct{})
	var release sync.Once
	releaseStop := func() { release.Do(func() { close(finishStop) }) }
	defer releaseStop()
	s.proc = &cobrowseProc{exited: make(chan struct{}), stop: func() error {
		close(stopStarted)
		<-finishStop
		return errors.New("synthetic stop failure")
	}}
	var pauses atomic.Int32
	lease, err := m.BindRecordingDriver(id, DriverAI, func() { pauses.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() {
		_, err := s.recoveryStop()
		stopped <- err
	}()
	<-stopStarted
	if _, err := m.BindRecordingDriver(id, DriverAI, func() {}); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("bound recorder while recovery stop was in progress: %v", err)
	}
	releaseStop()
	if err := <-stopped; err == nil {
		t.Fatal("unconfirmed stop was reported as complete")
	}
	if _, err := m.BindRecordingDriver(id, DriverAI, func() {}); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("bound recorder after unconfirmed recovery stop: %v", err)
	}
	select {
	case <-lease.Context().Done():
	default:
		t.Fatal("recovery stop left the original lease live")
	}
	if pauses.Load() != 1 {
		t.Fatalf("recovery stop signaled %d pauses, want 1", pauses.Load())
	}
}
