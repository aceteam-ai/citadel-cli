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
