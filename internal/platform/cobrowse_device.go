// Device presets and full-page screenshots for co-browse sessions
// (citadel-cli#2658).
package platform

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsemask"
)

// DevicePresetsV1 is the status capability value for set_device and the
// full_page screenshot. A platform must not send either to a node without it.
const DevicePresetsV1 = "device_presets_v1"

// DeviceDesktop is the device of a session with no preset; setting it clears
// all emulation, an explicit viewport included.
const DeviceDesktop = "desktop"

var errUnknownDevice = errors.New("device must be one of iphone, pixel, ipad or desktop")

// devicePreset is one fixed device: CSS pixel viewport, scale and identity.
type devicePreset struct {
	width, height int
	scale         float64
	userAgent     string
	platform      string
	// metadata is the client hints identity, for a browser that sends them.
	metadata map[string]any
}

var devicePresets = map[string]devicePreset{
	"iphone": {
		width: 393, height: 852, scale: 3, platform: "iPhone",
		userAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.5 Mobile/15E148 Safari/604.1",
	},
	"pixel": {
		width: 412, height: 915, scale: 2.625, platform: "Linux armv81",
		userAgent: "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/137.0.0.0 Mobile Safari/537.36",
		metadata: map[string]any{
			"platform": "Android", "platformVersion": "15.0.0", "architecture": "", "model": "Pixel 8", "mobile": true,
		},
	},
	"ipad": {
		width: 820, height: 1180, scale: 2, platform: "iPad",
		userAgent: "Mozilla/5.0 (iPad; CPU OS 18_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.5 Mobile/15E148 Safari/604.1",
	},
}

// emulation is the override a session holds on one page: an explicit viewport,
// or a preset when device is set. The zero value is no emulation.
type emulation struct {
	width, height int
	device        string
}

func (e emulation) scale() float64 {
	if e.device == "" {
		return 1
	}
	return devicePresets[e.device].scale
}

// apply sends the override over conn. hadDevice says conn still carries a
// preset whose identity and touch a plain viewport must remove.
func (e emulation) apply(ctx context.Context, conn *cdpConn, hadDevice bool) error {
	if e.device == "" {
		if _, err := conn.CallContext(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
			"width": e.width, "height": e.height, "deviceScaleFactor": 1, "mobile": false,
		}); err != nil || !hadDevice {
			return err
		}
		return clearDeviceIdentity(ctx, conn)
	}
	d := devicePresets[e.device]
	agent := map[string]any{"userAgent": d.userAgent, "platform": d.platform}
	if d.metadata != nil {
		agent["userAgentMetadata"] = d.metadata
	}
	for _, c := range []struct {
		method string
		params map[string]any
	}{
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": d.width, "height": d.height, "deviceScaleFactor": d.scale, "mobile": true}},
		{"Emulation.setUserAgentOverride", agent},
		{"Emulation.setTouchEmulationEnabled", map[string]any{"enabled": true, "maxTouchPoints": 5}},
	} {
		if _, err := conn.CallContext(ctx, c.method, c.params); err != nil {
			return err
		}
	}
	return nil
}

func clearDeviceIdentity(ctx context.Context, conn *cdpConn) error {
	// An empty user agent restores the browser's own.
	if _, err := conn.CallContext(ctx, "Emulation.setUserAgentOverride", map[string]any{"userAgent": ""}); err != nil {
		return err
	}
	_, err := conn.CallContext(ctx, "Emulation.setTouchEmulationEnabled", map[string]any{"enabled": false})
	return err
}

// clearEmulation removes every override. The explicit clears make the page
// current when the caller returns; if one fails, closing the connection still
// ends the override. The caller holds emulationMu.
func (s *cobrowseSession) clearEmulation(ctx context.Context) {
	s.mu.Lock()
	conn := s.viewportConn
	s.mu.Unlock()
	if conn != nil && !conn.failed {
		if _, err := conn.CallContext(ctx, "Emulation.clearDeviceMetricsOverride", nil); err == nil {
			_ = clearDeviceIdentity(ctx, conn)
		}
	}
	s.dropEmulation()
}

// deviceLocked is the device status reports. active is the active page's id
// when known: a preset belongs to one page, so a popup that became active is
// reported as desktop. The caller holds s.mu.
func (s *cobrowseSession) deviceLocked(active string) string {
	if s.emulation.device == "" || (active != "" && active != s.emulationTarget) {
		return DeviceDesktop
	}
	return s.emulation.device
}

// SetDevice applies a fixed device preset to the active page, or clears all
// emulation for DeviceDesktop. The page is not reloaded: the document already
// loaded keeps what the server sent to the earlier user agent.
func (m *CobrowseSessionManager) SetDevice(id, target, device string) (CobrowseSessionStatus, error) {
	if device == DeviceDesktop {
		return m.setEmulation(id, target, emulation{})
	}
	d, ok := devicePresets[device]
	if !ok {
		return CobrowseSessionStatus{}, errUnknownDevice
	}
	return m.setEmulation(id, target, emulation{width: d.width, height: d.height, device: device})
}

const (
	// maxFullPagePixels keeps a full-page image no larger than the largest
	// viewport screenshot (ValidateCobrowseViewport).
	maxFullPagePixels = maxViewportWidth * maxViewportHeight
	// maxFullPageSide is the browser's texture side limit; a longer image
	// comes back blank or repeated.
	maxFullPageSide = 16384
)

// fullPageScale is the factor, at most 1, that fits a page of w by h CSS
// pixels into the image bounds.
func fullPageScale(w, h float64) float64 {
	return min(1, maxFullPageSide/w, maxFullPageSide/h, math.Sqrt(maxFullPagePixels/(w*h)))
}

// ScreenshotFullPage captures the whole scrollable page as base64 PNG, one
// image pixel per CSS pixel, scaled down when it exceeds the image bounds. An
// empty target reads the active page.
func (m *CobrowseSessionManager) ScreenshotFullPage(id, target string) (string, CobrowseTarget, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return "", CobrowseTarget{}, err
	}
	p, info, err := s.pinRead(target)
	if err != nil {
		return "", info, err
	}
	b, cancel := newActionBudget()
	defer cancel()
	conn, err := openCDPConn(b.act, p)
	if err != nil {
		return "", info, err
	}
	defer conn.Close()
	if err := p.check(); err != nil {
		return "", info, err
	}
	if _, err := cobrowsemask.Install(conn.Call); err != nil {
		return "", info, err
	}
	metrics, err := conn.Call("Page.getLayoutMetrics", nil)
	if err != nil {
		return "", info, err
	}
	content, _ := metrics["cssContentSize"].(map[string]any)
	size, ok := dimensionsFromCDP(content, "width", "height")
	if !ok || size.Width == 0 || size.Height == 0 {
		return "", info, errors.New("the page size could not be read for a full-page screenshot")
	}
	if err := p.check(); err != nil {
		return "", info, err
	}
	data, err := s.captureFullPage(b.act, conn, size)
	if err != nil {
		return "", info, err
	}
	if err := p.check(); err != nil {
		return "", info, err
	}
	return data, info, nil
}

// captureFullPage takes the clipped capture. Chrome resizes the page for it and
// then restores only the override of the connection that asked, so on an
// emulated page it must run on the retained connection: from any other one it
// would silently end the emulation (TestCobrowseRealBrowserDevicePresets).
// The caller masked and measured conn's page, so the retained connection is
// used only when it is on that same page; a popup is captured over conn.
func (s *cobrowseSession) captureFullPage(ctx context.Context, conn *cdpConn, size CobrowseDimensions) (string, error) {
	s.emulationMu.Lock()
	defer s.emulationMu.Unlock()
	w, h := float64(size.Width), float64(size.Height)
	retained, em := s.emulationFor(conn.target.WebSocketDebuggerURL)
	if retained != nil {
		conn = retained
	}
	res, err := conn.CallContext(ctx, "Page.captureScreenshot", map[string]any{
		"format": "png", "optimizeForSpeed": true, "captureBeyondViewport": true,
		"clip": map[string]any{"x": 0, "y": 0, "width": w, "height": h, "scale": fullPageScale(w, h) / em.scale()},
	})
	if err != nil {
		if retained != nil && retained.failed {
			// The poisoned connection took the override with it.
			s.dropEmulation()
			s.persistRecord()
		}
		return "", err
	}
	data, _ := res["data"].(string)
	if data == "" {
		return "", errors.New("empty screenshot data from CDP")
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil {
		return "", fmt.Errorf("screenshot not valid base64: %w", err)
	}
	return data, nil
}
