//go:build linux

package platform

import "testing"

func TestCobrowseRealBrowserDevicePresets(t *testing.T) {
	e := newRealEnv(t)
	runDevicePresetsRealBrowser(t, e.manager())
}

// A worker restart by exec re-adopts the session with its preset.
func TestCobrowseRealBrowserDeviceSurvivesReadoption(t *testing.T) {
	e := newRealEnv(t)
	m1 := e.manager()
	st := startReal(t, m1, testPage(t))
	if _, err := m1.SetDevice(st.ID, "", "iphone"); err != nil {
		t.Fatal(err)
	}
	s1, err := m1.sessionForAction(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	s1.dropEmulation() // the exec closes the old worker's connection
	m2 := e.manager()
	m2.Recover()
	t.Cleanup(func() { _ = m2.Stop(st.ID) })
	got, ok := m2.SessionStatus(st.ID)
	if !ok || got.Device != "iphone" {
		t.Fatalf("re-adopted session: found=%v device=%q", ok, got.Device)
	}
	ua, err := runtimeEvaluate(pin{port: st.DebugPort}, "navigator.userAgent")
	if err != nil || ua != devicePresets["iphone"].userAgent {
		t.Fatalf("re-adopted user agent = %v, %v", ua, err)
	}
}
