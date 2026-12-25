package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// NetworkThrottleV1 is the status capability value for SetThrottle.
const NetworkThrottleV1 = "network_throttle_v1"

// ThrottleNone is the preset that clears throttling, and the reported state of
// a session without any.
const ThrottleNone = "none"

// throttleConditions are Network.emulateNetworkConditions values: latency in
// milliseconds, throughput in bytes per second (-1 is unlimited).
type throttleConditions struct {
	Offline            bool    `json:"offline"`
	Latency            float64 `json:"latency"`
	DownloadThroughput float64 `json:"downloadThroughput"`
	UploadThroughput   float64 `json:"uploadThroughput"`
}

// throttlePresets is the closed preset table. The two network profiles use the
// values of the browser's own DevTools presets of the same name.
var throttlePresets = map[string]throttleConditions{
	ThrottleNone: {DownloadThroughput: -1, UploadThroughput: -1},
	"offline":    {Offline: true, DownloadThroughput: -1, UploadThroughput: -1},
	"slow_3g":    {Latency: 2000, DownloadThroughput: 50_000, UploadThroughput: 50_000},
	"fast_4g":    {Latency: 165, DownloadThroughput: 1_012_500, UploadThroughput: 168_750},
}

// ValidateThrottlePreset refuses a preset outside the table, without echoing it.
func ValidateThrottlePreset(preset string) error {
	if _, ok := throttlePresets[preset]; !ok {
		return errors.New("throttle preset must be one of none, offline, slow_3g or fast_4g")
	}
	return nil
}

var errThrottleConnLost = errors.New("the browser connection holding the network throttle was lost")

// throttleConn holds one page's throttle. The browser drops the emulation when
// the DevTools connection that set it closes, so the connection stays open for
// as long as the throttle does, and is never used for anything else.
type throttleConn struct {
	conn *cdpConn
	page string
	// preset is guarded by the session's mu.
	preset string
	nextID int64
	reply  chan effectMessage
	lost   chan struct{}
}

// readLoop drains the connection and, when it ends, withdraws the throttle
// from status: the page is no longer throttled.
func (c *throttleConn) readLoop(s *cobrowseSession) {
	defer func() {
		c.conn.Close()
		close(c.lost)
		s.mu.Lock()
		if s.throttle == c {
			s.throttle = nil
		}
		s.mu.Unlock()
	}()
	for {
		_, raw, err := c.conn.ws.ReadMessage()
		if err != nil {
			return
		}
		var msg effectMessage
		if json.Unmarshal(raw, &msg) != nil || msg.ID == 0 {
			continue
		}
		select {
		case c.reply <- msg:
		default: // a reply nobody waits for any more
		}
	}
}

// apply sends one preset and waits for the browser to accept it. A failure
// leaves the page's conditions unknown, so the caller closes the connection.
func (c *throttleConn) apply(ctx context.Context, conditions throttleConditions) error {
	c.nextID++
	_ = c.conn.ws.SetWriteDeadline(contextDeadlineOr(ctx, 5*time.Second))
	if err := c.conn.ws.WriteJSON(map[string]any{
		"id": c.nextID, "method": "Network.emulateNetworkConditions", "params": conditions,
	}); err != nil {
		return errThrottleConnLost
	}
	for {
		select {
		case msg := <-c.reply:
			if msg.ID != c.nextID {
				continue
			}
			if len(msg.Error) != 0 {
				return errors.New("the browser refused network emulation")
			}
			return nil
		case <-c.lost:
			return errThrottleConnLost
		case <-ctx.Done():
			return fmt.Errorf("set throttle: %w", ctx.Err())
		}
	}
}

// SetThrottle applies one preset to the session's active page. It is refused
// while a human drives, and ends with the session or a worker restart.
func (m *CobrowseSessionManager) SetThrottle(id, preset string) (CobrowseSessionStatus, error) {
	if err := ValidateThrottlePreset(preset); err != nil {
		return CobrowseSessionStatus{}, err
	}
	var st CobrowseSessionStatus
	// The assertion holds the session's action lock, so one preset is applied
	// at a time and never in the middle of another dispatched action.
	err := m.WithTargetAssertion(id, "", func() error {
		s, err := m.sessionForAction(id)
		if err != nil {
			return err
		}
		b, cancel := newActionBudget()
		defer cancel()
		if err := s.setThrottle(b, preset); err != nil {
			return err
		}
		s.markAction()
		st = s.statusCtx(b.op)
		return nil
	})
	return st, err
}

func (s *cobrowseSession) setThrottle(b actionBudget, preset string) error {
	p, err := s.pinActionCtx(b.op)
	if err != nil {
		return err
	}
	s.mu.Lock()
	held := s.throttle
	s.mu.Unlock()
	c := held
	// Conditions belong to the page, not the connection, so a second connection
	// to the same page would be undone when the first one closes. Reuse it.
	if c == nil || (p.ws != "" && c.page != p.ws) {
		if held == nil && preset == ThrottleNone {
			return s.fence(b.op, p)
		}
		conn, err := openCDPConnWithLifetime(b.act, context.Background(), p)
		if err != nil {
			return err
		}
		c = &throttleConn{conn: conn, page: conn.target.WebSocketDebuggerURL, reply: make(chan effectMessage, 1), lost: make(chan struct{})}
		_ = conn.ws.SetReadDeadline(time.Time{})
		go c.readLoop(s)
	}
	if err := s.fence(b.op, p); err != nil {
		if c != held {
			c.conn.Close()
		}
		return err
	}
	if err := c.apply(b.act, throttlePresets[preset]); err != nil {
		c.conn.Close()
		return err
	}
	s.mu.Lock()
	// The session may have been stopped, or the connection lost, meanwhile.
	keep := s.proc != nil && preset != ThrottleNone
	select {
	case <-c.lost:
		keep = false
		err = errThrottleConnLost
	default:
	}
	c.preset = preset
	s.throttle = nil
	if keep {
		s.throttle = c
	}
	s.mu.Unlock()
	if !keep {
		c.conn.Close()
	}
	if held != nil && held != c {
		held.conn.Close()
	}
	return err
}

// throttleLocked is the preset in force, ThrottleNone when nothing holds one.
func (s *cobrowseSession) throttleLocked() string {
	if s.throttle == nil {
		return ThrottleNone
	}
	return s.throttle.preset
}
