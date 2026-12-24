//go:build linux

package platform

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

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

// On an untracked session a full-page image shows the popup being driven, not
// the opener that holds the preset and was never masked.
func TestCobrowseRealBrowserFullPageOfUntrackedPopup(t *testing.T) {
	e := newRealEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/popup" {
			fmt.Fprint(w, `<!doctype html><title>popup</title><body style="margin:0;height:1500px;background:#0f0">`)
			return
		}
		fmt.Fprint(w, `<!doctype html><title>opener</title><body style="margin:0;height:1500px;background:#f00"><button id="pop" onclick="window.open('/popup','_blank')">popup</button>`)
	}))
	t.Cleanup(srv.Close)
	m := e.manager()
	st := startReal(t, m, srv.URL)
	if _, err := m.SetDevice(st.ID, "", "iphone"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Click(st.ID, "#pop", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !waitUntilReal(30*time.Second, func() bool {
		v, err := runtimeEvaluate(pin{port: st.DebugPort}, "document.title + document.readyState")
		return err == nil && v == "popupcomplete"
	}) {
		t.Fatal("the popup did not become the driven page")
	}
	if got, _ := m.SessionStatus(st.ID); got.Device != DeviceDesktop {
		t.Fatalf("popup device = %q", got.Device)
	}
	data, _, err := m.ScreenshotFullPage(st.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	if r, g, _, _ := img.At(b.Dx()/2, b.Dy()/2).RGBA(); r > 0x2000 || g < 0xe000 {
		t.Fatalf("the image does not show the popup: r=%x g=%x", r, g)
	}
}
