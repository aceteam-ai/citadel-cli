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
// keeps the target assertion active through the page and driver fences. It
// replaces an active device preset.
func (m *CobrowseSessionManager) SetViewportForTarget(id, target string, width, height int) (CobrowseSessionStatus, error) {
	if err := ValidateCobrowseViewport(width, height); err != nil {
		return CobrowseSessionStatus{}, err
	}
	return m.setEmulation(id, target, emulation{width: width, height: height})
}

func (m *CobrowseSessionManager) setEmulation(id, target string, em emulation) (CobrowseSessionStatus, error) {
	var status CobrowseSessionStatus
	err := m.WithTargetAssertion(id, target, func() error {
		var err error
		status, err = m.setEmulationAsserted(id, em)
		return err
	})
	return status, err
}

func (m *CobrowseSessionManager) setEmulationAsserted(id string, em emulation) (CobrowseSessionStatus, error) {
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
	s.emulationMu.Lock()
	defer s.emulationMu.Unlock()
	if err := s.fence(b.op, p); err != nil {
		return CobrowseSessionStatus{}, err
	}
	if em == (emulation{}) {
		s.clearEmulation(b.act)
		s.persistRecord()
		s.markAction()
		return s.statusCtx(b.op), nil
	}
	page := p
	if page.ws == "" {
		// Without page tracking the pin names no page; resolve the one driven
		// now, so an override held on another page is not taken for its own.
		t, err := pickTargetContext(b.act, p.port)
		if err != nil {
			return CobrowseSessionStatus{}, err
		}
		page.id, page.ws = t.ID, t.WebSocketDebuggerURL
	}
	existingConn, current := s.emulationFor(page.ws)
	if existingConn != nil && !existingConn.failed {
		if err := em.apply(b.act, existingConn, current.device != ""); err == nil {
			// The browser holds em now, whatever the fence says.
			s.mu.Lock()
			s.emulation = em
			s.mu.Unlock()
			s.persistRecord()
			if err := s.fence(b.op, p); err != nil {
				return CobrowseSessionStatus{}, err
			}
			s.markAction()
			return s.statusCtx(b.op), nil
		}
	}
	if existingConn != nil {
		s.dropEmulation()
		s.persistRecord()
		if err := b.act.Err(); err != nil {
			return CobrowseSessionStatus{}, err
		}
	}
	if err := s.attachEmulation(b.act, page, em, func() error { return s.fence(b.op, p) }); err != nil {
		return CobrowseSessionStatus{}, err
	}
	s.persistRecord()
	s.markAction()
	return s.statusCtx(b.op), nil
}

// attachEmulation applies em over a new connection to p's page and keeps that
// connection: Chrome drops an override when the connection that set it closes.
func (s *cobrowseSession) attachEmulation(ctx context.Context, p pin, em emulation, fence func() error) error {
	lifetimeCtx, lifetimeCancel := context.WithCancel(context.Background())
	conn, err := openCDPConnWithLifetime(ctx, lifetimeCtx, p)
	if err != nil {
		lifetimeCancel()
		return err
	}
	if err = em.apply(ctx, conn, false); err == nil && fence != nil {
		err = fence()
	}
	if err != nil {
		lifetimeCancel()
		conn.Close()
		return err
	}
	s.mu.Lock()
	previousConn, previousCancel := s.viewportConn, s.viewportCancel
	s.viewportConn, s.viewportCancel = conn, lifetimeCancel
	s.emulation, s.emulationTarget = em, p.id
	if p.id == "" {
		s.emulationTarget = conn.target.ID
	}
	s.mu.Unlock()
	if previousCancel != nil {
		previousCancel()
	}
	if previousConn != nil {
		previousConn.Close()
	}
	return nil
}

// emulationFor returns the retained connection and its override when they are
// on the page whose debugger URL is ws, or nil. The caller holds emulationMu.
func (s *cobrowseSession) emulationFor(ws string) (*cdpConn, emulation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewportConn == nil || s.viewportConn.target.WebSocketDebuggerURL != ws {
		return nil, emulation{}
	}
	return s.viewportConn, s.emulation
}

// dropEmulation closes the retained connection, which ends its override. The
// caller holds emulationMu.
func (s *cobrowseSession) dropEmulation() {
	s.mu.Lock()
	conn, cancel := s.viewportConn, s.viewportCancel
	s.viewportConn, s.viewportCancel = nil, nil
	s.emulation, s.emulationTarget = emulation{}, ""
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if conn != nil {
		conn.Close()
	}
}

// restoreEmulation reattaches the CDP override after worker adoption. It
// restores browser geometry already requested for this session, including
// while the human driver has control.
func (s *cobrowseSession) restoreEmulation(em emulation) error {
	if em.device != "" {
		preset, ok := devicePresets[em.device]
		if !ok {
			return errUnknownDevice
		}
		em.width, em.height = preset.width, preset.height
	}
	if err := ValidateCobrowseViewport(em.width, em.height); err != nil {
		return err
	}
	s.emulationMu.Lock()
	defer s.emulationMu.Unlock()
	s.mu.Lock()
	proc, tracking := s.proc, s.tracking
	s.mu.Unlock()
	if proc == nil {
		return ErrNotStarted
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := pin{port: proc.debugPort}
	if tracking {
		var err error
		p, err = pinForCtx(ctx, proc.debugPort)
		if err != nil {
			return err
		}
	}
	return s.attachEmulation(ctx, p, em, nil)
}

// withViewportMetrics probes only explicitly resized sessions, so ordinary
// status reads do not gain another browser round trip.
func (s *cobrowseSession) withViewportMetrics(parent context.Context, port int, st *CobrowseSessionStatus) {
	s.mu.Lock()
	configured, tracking := s.emulation != (emulation{}), s.tracking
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
