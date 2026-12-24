package platform

import (
	"errors"
	"strings"
	"testing"
)

func TestDevicePresetTable(t *testing.T) {
	if len(devicePresets) != 3 {
		t.Fatalf("presets = %d, want iphone, pixel and ipad", len(devicePresets))
	}
	for name, token := range map[string]string{"iphone": "iPhone", "pixel": "Android", "ipad": "iPad"} {
		d, ok := devicePresets[name]
		if !ok {
			t.Fatalf("no preset %q", name)
		}
		if err := ValidateCobrowseViewport(d.width, d.height); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if d.scale <= 1 || d.width >= d.height || !strings.Contains(d.userAgent, token) {
			t.Errorf("%s preset = %+v", name, d)
		}
	}
}

func TestFullPageScaleStaysInBounds(t *testing.T) {
	if got := fullPageScale(393, 4000); got != 1 {
		t.Fatalf("ordinary page scale = %v, want 1", got)
	}
	for _, p := range [][2]float64{{393, 200000}, {1440, 60000}, {60000, 900}, {1 << 20, 1 << 20}} {
		s := fullPageScale(p[0], p[1])
		w, h := p[0]*s, p[1]*s
		if s <= 0 || s >= 1 || w > maxFullPageSide+0.001 || h > maxFullPageSide+0.001 || w*h > maxFullPagePixels+1 {
			t.Errorf("page %v scaled by %v to %vx%v", p, s, w, h)
		}
	}
}

func TestSetDeviceStatusAndClear(t *testing.T) {
	m, st, f := startSessionOnFakeCDP(t)
	t.Cleanup(func() { _ = m.StopAll() })
	if st.Device != DeviceDesktop || st.DevicePresets != DevicePresetsV1 {
		t.Fatalf("start status device=%q device_presets=%q", st.Device, st.DevicePresets)
	}
	for _, bad := range []string{"", "iPhone", "blackberry"} {
		if _, err := m.SetDevice(st.ID, "", bad); !errors.Is(err, errUnknownDevice) {
			t.Fatalf("device %q = %v, want a refusal", bad, err)
		}
	}
	if n := len(f.callsFor("Emulation.setDeviceMetricsOverride")); n != 0 {
		t.Fatalf("a refused device reached the browser %d times", n)
	}
	got, err := m.SetDevice(st.ID, "", "iphone")
	if err != nil || got.Device != "iphone" {
		t.Fatalf("set iphone: device=%q err=%v", got.Device, err)
	}
	metrics := f.callsFor("Emulation.setDeviceMetricsOverride")[0].Params
	want := devicePresets["iphone"]
	if metrics["width"] != float64(want.width) || metrics["mobile"] != true || metrics["deviceScaleFactor"] != want.scale {
		t.Fatalf("metrics = %+v", metrics)
	}
	// An explicit viewport replaces the preset, its identity included.
	if got, err = m.SetViewport(st.ID, 800, 600); err != nil || got.Device != DeviceDesktop {
		t.Fatalf("viewport after a preset: device=%q err=%v", got.Device, err)
	}
	agents := f.callsFor("Emulation.setUserAgentOverride")
	touch := f.callsFor("Emulation.setTouchEmulationEnabled")
	if agents[len(agents)-1].Params["userAgent"] != "" || touch[len(touch)-1].Params["enabled"] != false {
		t.Fatalf("preset identity kept: %+v %+v", agents, touch)
	}
	if _, err = m.SetDevice(st.ID, "", "pixel"); err != nil {
		t.Fatal(err)
	}
	if got, err = m.SetDevice(st.ID, "", DeviceDesktop); err != nil || got.Device != DeviceDesktop || got.Viewport != nil {
		t.Fatalf("desktop: %+v err=%v", got, err)
	}
	if len(f.callsFor("Emulation.clearDeviceMetricsOverride")) != 1 {
		t.Fatal("desktop did not clear the metrics override")
	}
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetDevice(st.ID, "", "ipad"); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("set_device during handoff = %v, want ErrHandedOff", err)
	}
	if _, _, err := m.ScreenshotFullPage(st.ID, ""); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("full-page screenshot during handoff = %v, want ErrHandedOff", err)
	}
}

// A preset belongs to one page: a popup that became active is not emulated.
func TestDeviceIsReportedForItsOwnPageOnly(t *testing.T) {
	s := &cobrowseSession{emulation: emulation{width: 393, height: 852, device: "iphone"}, emulationTarget: "a"}
	if got := s.deviceLocked("a"); got != "iphone" {
		t.Fatalf("own page = %q", got)
	}
	if got := s.deviceLocked("popup"); got != DeviceDesktop {
		t.Fatalf("popup = %q", got)
	}
}
