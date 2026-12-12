package platform

import (
	"context"
	"fmt"
	"math"
	"time"
)

// CobrowseDimensions are CSS pixel dimensions, not device pixels.
type CobrowseDimensions struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// CobrowseViewportV1 is the node capability for CSS pixel viewport control.
const CobrowseViewportV1 = "css_pixels_v1"

const (
	minViewportWidth  = 320
	maxViewportWidth  = 3840
	minViewportHeight = 240
	maxViewportHeight = 2160
)

// ValidateCobrowseViewport bounds the browser's device metrics override.
func ValidateCobrowseViewport(width, height int) error {
	if width < minViewportWidth || width > maxViewportWidth ||
		height < minViewportHeight || height > maxViewportHeight {
		return fmt.Errorf("viewport must be %d..%d pixels wide and %d..%d pixels high",
			minViewportWidth, maxViewportWidth, minViewportHeight, maxViewportHeight)
	}
	return nil
}

// SetViewport resizes the active page without a target assertion.
func (m *CobrowseSessionManager) SetViewport(id string, width, height int) (CobrowseSessionStatus, error) {
	return m.SetViewportForTarget(id, "", width, height)
}

// SetViewportForTarget serializes the resize with other scripted actions and
// keeps the target assertion active through the page and driver fences.
func (m *CobrowseSessionManager) SetViewportForTarget(id, target string, width, height int) (CobrowseSessionStatus, error) {
	if err := ValidateCobrowseViewport(width, height); err != nil {
		return CobrowseSessionStatus{}, err
	}
	var status CobrowseSessionStatus
	err := m.WithTargetAssertion(id, target, func() error {
		var resizeErr error
		status, resizeErr = m.setViewportAsserted(id, width, height)
		return resizeErr
	})
	return status, err
}

func (m *CobrowseSessionManager) setViewportAsserted(id string, width, height int) (CobrowseSessionStatus, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return CobrowseSessionStatus{}, err
	}
	b, cancel := newActionBudget()
	defer cancel()
	p, err := s.pinActionCtx(b.op)
	if err != nil {
		return CobrowseSessionStatus{}, err
	}
	if err := s.fence(b.op, p); err != nil {
		return CobrowseSessionStatus{}, err
	}
	s.mu.Lock()
	existingConn := s.viewportConn
	samePage := existingConn != nil && (p.ws == "" || existingConn.target.WebSocketDebuggerURL == p.ws)
	s.mu.Unlock()
	if samePage && !existingConn.failed {
		if _, err := existingConn.CallContext(b.act, "Emulation.setDeviceMetricsOverride", viewportOverride(width, height)); err == nil {
			if err := s.fence(b.op, p); err != nil {
				return CobrowseSessionStatus{}, err
			}
			s.mu.Lock()
			s.viewportWidth, s.viewportHeight = width, height
			s.mu.Unlock()
			s.persistRecord()
			s.markAction()
			return s.statusCtx(b.op), nil
		}
	}
	if samePage {
		s.mu.Lock()
		oldCancel := s.viewportCancel
		s.viewportConn, s.viewportCancel = nil, nil
		s.viewportConfigured = false
		s.viewportWidth, s.viewportHeight = 0, 0
		s.mu.Unlock()
		if oldCancel != nil {
			oldCancel()
		}
		existingConn.Close()
		s.persistRecord()
		if err := b.act.Err(); err != nil {
			return CobrowseSessionStatus{}, err
		}
	}
	lifetimeCtx, lifetimeCancel := context.WithCancel(context.Background())
	conn, err := openCDPConnWithLifetime(b.act, lifetimeCtx, p)
	if err != nil {
		lifetimeCancel()
		return CobrowseSessionStatus{}, err
	}
	retain := false
	defer func() {
		if !retain {
			lifetimeCancel()
			conn.Close()
		}
	}()
	if _, err := conn.CallContext(b.act, "Emulation.setDeviceMetricsOverride", viewportOverride(width, height)); err != nil {
		return CobrowseSessionStatus{}, err
	}
	if err := s.fence(b.op, p); err != nil {
		return CobrowseSessionStatus{}, err
	}
	s.mu.Lock()
	previousConn, previousCancel := s.viewportConn, s.viewportCancel
	s.viewportConn, s.viewportCancel = conn, lifetimeCancel
	s.viewportConfigured = true
	s.viewportWidth, s.viewportHeight = width, height
	s.mu.Unlock()
	retain = true
	if previousCancel != nil {
		previousCancel()
	}
	if previousConn != nil {
		previousConn.Close()
	}
	s.persistRecord()
	s.markAction()
	return s.statusCtx(b.op), nil
}

func viewportOverride(width, height int) map[string]any {
	return map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false}
}

// restoreViewport reattaches the CDP override after worker adoption. It
// restores browser geometry already requested for this session, including
// while the human driver has control.
func (s *cobrowseSession) restoreViewport(width, height int) error {
	if err := ValidateCobrowseViewport(width, height); err != nil {
		return err
	}
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	s.mu.Lock()
	proc, tracking := s.proc, s.tracking
	s.mu.Unlock()
	if proc == nil {
		return ErrNotStarted
	}
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dialCancel()
	p := pin{port: proc.debugPort}
	if tracking {
		var err error
		p, err = pinForCtx(dialCtx, proc.debugPort)
		if err != nil {
			return err
		}
	}
	lifetimeCtx, lifetimeCancel := context.WithCancel(context.Background())
	conn, err := openCDPConnWithLifetime(dialCtx, lifetimeCtx, p)
	if err != nil {
		lifetimeCancel()
		return err
	}
	if _, err := conn.CallContext(dialCtx, "Emulation.setDeviceMetricsOverride", viewportOverride(width, height)); err != nil {
		lifetimeCancel()
		conn.Close()
		return err
	}
	s.mu.Lock()
	s.viewportConn, s.viewportCancel = conn, lifetimeCancel
	s.viewportConfigured = true
	s.viewportWidth, s.viewportHeight = width, height
	s.mu.Unlock()
	return nil
}

// withViewportMetrics probes only explicitly resized sessions, so ordinary
// status reads do not gain another browser round trip.
func (s *cobrowseSession) withViewportMetrics(parent context.Context, port int, st *CobrowseSessionStatus) {
	s.mu.Lock()
	configured, tracking := s.viewportConfigured, s.tracking
	s.mu.Unlock()
	if !configured {
		return
	}
	ctx, cancel := context.WithTimeout(parent, cobrowseStatusProbeTimeout)
	defer cancel()
	p := pin{port: port}
	if tracking {
		var err error
		p, err = pinForCtx(ctx, port)
		if err != nil {
			return
		}
	}
	conn, err := openCDPConn(ctx, p)
	if err != nil {
		return
	}
	defer conn.Close()
	result, err := conn.Call("Page.getLayoutMetrics", nil)
	if err != nil {
		return
	}
	visual, _ := result["cssVisualViewport"].(map[string]any)
	content, _ := result["cssContentSize"].(map[string]any)
	viewport, ok := dimensionsFromCDP(visual, "clientWidth", "clientHeight")
	if !ok {
		return
	}
	scroll, ok := dimensionsFromCDP(content, "width", "height")
	if !ok {
		return
	}
	st.Viewport, st.PageScroll = &viewport, &scroll
}

func dimensionsFromCDP(fields map[string]any, widthKey, heightKey string) (CobrowseDimensions, bool) {
	width, wok := fields[widthKey].(float64)
	height, hok := fields[heightKey].(float64)
	if !wok || !hok || !isValidDimension(width) || !isValidDimension(height) {
		return CobrowseDimensions{}, false
	}
	return CobrowseDimensions{Width: int(math.Round(width)), Height: int(math.Round(height))}, true
}

func isValidDimension(n float64) bool {
	return n >= 0 && n <= 1<<20 && !math.IsNaN(n) && !math.IsInf(n, 0)
}
