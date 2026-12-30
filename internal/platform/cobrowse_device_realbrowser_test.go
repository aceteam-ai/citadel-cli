package platform

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// runDevicePresetsRealBrowser is the shared real-browser scenario
// (citadel-cli#2658). The OS-specific tests supply the manager.
func runDevicePresetsRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	// A tall page whose last 100 pixels are red, so a blank or repeated tail
	// in a full-page image is caught.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		h := 4900
		if r.URL.Path == "/long" {
			h = 39900
		}
		fmt.Fprintf(w, `<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><title>device</title><style>body{margin:0;background:#fff}</style><p id="ua" style="margin:0;height:%dpx;overflow:hidden">%s</p><div style="height:100px;background:#f00"></div>`, h, r.UserAgent())
	}))
	t.Cleanup(srv.Close)
	st, err := m.StartSession(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	eval := func(expr string) any {
		t.Helper()
		v, err := runtimeEvaluate(pin{port: st.DebugPort}, expr)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	desktopWidth, desktopAgent := eval("innerWidth"), eval("navigator.userAgent")
	assertDevice := func(when, name string) {
		t.Helper()
		d := devicePresets[name]
		if w := eval("innerWidth"); w != float64(d.width) {
			t.Fatalf("%s: innerWidth = %v, want %d", when, w, d.width)
		}
		if r := eval("devicePixelRatio"); r != d.scale {
			t.Fatalf("%s: devicePixelRatio = %v, want %v", when, r, d.scale)
		}
		if ua := eval("navigator.userAgent"); ua != d.userAgent {
			t.Fatalf("%s: userAgent = %v", when, ua)
		}
		if n := eval("navigator.maxTouchPoints"); n != float64(5) {
			t.Fatalf("%s: maxTouchPoints = %v", when, n)
		}
		if got, _ := m.SessionStatus(st.ID); got.Device != name {
			t.Fatalf("%s: status device = %q", when, got.Device)
		}
	}
	fullPage := func() image.Image {
		t.Helper()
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
		t.Logf("full page image %dx%d, %d bytes", b.Dx(), b.Dy(), len(raw))
		isRed := func(y int) bool {
			r, g, _, _ := img.At(b.Dx()/2, y).RGBA()
			return r > 0xe000 && g < 0x2000
		}
		if !isRed(b.Dy()-5) || isRed(b.Dy()/2) {
			t.Fatal("the full-page image does not show the whole page")
		}
		return img
	}
	near := func(got, want int) bool { return got >= want-1 && got <= want+1 }

	fullPage() // no emulation
	for _, name := range []string{"iphone", "pixel", "ipad"} {
		if _, err := m.SetDevice(st.ID, "", name); err != nil {
			t.Fatal(err)
		}
		assertDevice("after set_device "+name, name)
		if b := fullPage().Bounds(); !near(b.Dx(), devicePresets[name].width) || !near(b.Dy(), 5000) {
			t.Fatalf("%s full page image is %v", name, b)
		}
		assertDevice("after a full-page screenshot on "+name, name)
	}

	// Another host name puts the page in another site and renderer.
	other := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	for _, u := range []string{srv.URL + "/next", other + "/long"} {
		if _, err := m.Navigate(st.ID, u); err != nil {
			t.Fatal(err)
		}
		assertDevice("after navigating to "+u, "ipad")
		if ua := eval(`document.getElementById("ua").textContent`); ua != devicePresets["ipad"].userAgent {
			t.Fatalf("server saw user agent %v", ua)
		}
	}
	if b := fullPage().Bounds(); b.Dx()*b.Dy() > maxFullPagePixels*101/100 || b.Dy() > maxFullPageSide {
		t.Fatalf("long page image %v is over the bounds", b)
	}
	assertDevice("after a scaled full-page screenshot", "ipad")

	if _, err := m.SetDevice(st.ID, "", DeviceDesktop); err != nil {
		t.Fatal(err)
	}
	if w := eval("innerWidth"); w != desktopWidth {
		t.Fatalf("desktop innerWidth = %v, want %v", w, desktopWidth)
	}
	if _, err := m.Navigate(st.ID, srv.URL+"/last"); err != nil {
		t.Fatal(err)
	}
	if ua := eval(`navigator.userAgent + "|" + document.getElementById("ua").textContent`); ua != fmt.Sprintf("%v|%v", desktopAgent, desktopAgent) {
		t.Fatalf("desktop user agent = %v, want %v", ua, desktopAgent)
	}
	if n := eval("navigator.maxTouchPoints"); n == float64(5) {
		t.Fatal("touch emulation survived desktop")
	}
}
