package cobrowsestream

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
	"github.com/gorilla/websocket"
)

// frameHolder is a single-slot, coalescing frame buffer: it keeps only the
// LATEST screencast frame plus a one-deep signal. A viewer that cannot keep up
// therefore drops intermediate frames instead of growing an unbounded queue --
// memory stays bounded to one frame no matter how far behind the viewer falls.
type frameHolder struct {
	mu     sync.Mutex
	latest []byte
	epoch  uint64
	seen   bool
	signal chan struct{}
}

func newFrameHolder() *frameHolder {
	return &frameHolder{epoch: 1, signal: make(chan struct{}, 1)}
}

// set accepts a frame only while its target is current. The epoch check and
// publication share the lock with advance, so a detached page cannot publish
// after the new target clears the buffer.
func (h *frameHolder) set(epoch uint64, b []byte) {
	h.mu.Lock()
	if h.epoch != epoch {
		h.mu.Unlock()
		return
	}
	h.latest = b
	h.seen = true
	h.mu.Unlock()
	select {
	case h.signal <- struct{}{}:
	default:
	}
}

func (h *frameHolder) setFallback(epoch uint64, b []byte) {
	h.mu.Lock()
	if h.epoch != epoch || h.seen {
		h.mu.Unlock()
		return
	}
	h.latest = b
	h.seen = true
	h.mu.Unlock()
	select {
	case h.signal <- struct{}{}:
	default:
	}
}

func (h *frameHolder) advance() uint64 {
	h.mu.Lock()
	h.epoch++
	h.latest = nil
	h.seen = false
	epoch := h.epoch
	h.mu.Unlock()
	return epoch
}

func (h *frameHolder) current() (uint64, bool) {
	h.mu.Lock()
	epoch, seen := h.epoch, h.seen
	h.mu.Unlock()
	return epoch, seen
}

// take returns and clears the latest frame, or nil if none is pending.
func (h *frameHolder) take() []byte {
	h.mu.Lock()
	b := h.latest
	h.latest = nil
	h.mu.Unlock()
	return b
}

// peek returns the latest pending frame WITHOUT clearing it, or nil if none is
// pending. The paced writer peeks so a frame deferred by the rate cap stays in
// the holder for the trailing send; a newer frame simply overwrites it.
func (h *frameHolder) peek() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.latest
}

// handleStream serves one viewer: it attaches CDP screencast to the addressed
// session, streams JPEG frames to the viewer, and forwards the viewer's input
// back to the session. Every exit path tears the CDP attachment down (defer
// Close) and releases its viewer claim. Only the current viewer's release
// detaches the session, so a takeover preserves explicit driver state.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	var admittedHash string
	if source := s.cfg.PermissionSource; source != nil {
		p, err := source()
		if err != nil || !config.CapabilityEnabled(p, "browser") {
			http.Error(w, "browser access disabled", http.StatusForbidden)
			return
		}
		admittedHash = p.PasscodeHash
	}

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Printf("websocket upgrade failed for %s: %v", r.RemoteAddr, err)
		return
	}
	defer conn.Close()
	if source := s.cfg.PermissionSource; source != nil {
		watchCtx, stopWatch := context.WithCancel(r.Context())
		defer stopWatch()
		go source.Watch(watchCtx, "browser", admittedHash, func() { _ = conn.Close() })
	}

	if id == "" {
		s.rejectViewer(conn, "missing session id")
		return
	}

	debugPort, ok := s.session.AttachTarget(id)
	if !ok {
		s.rejectViewer(conn, "session not found or not attachable")
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Two-speed frame pacing (citadel-cli#1631): the writer below caps sent
	// frames at maxFPS while the stream is ACTIVE and at WatchFPS while merely
	// watched, and never resends a frame byte-identical to the last one sent.
	// Pacing lives ONLY in the writer; the CDP screencast acks stay immediate.
	maxFPS := s.cfg.MaxFPS
	if hint, ok := parseMaxFPSHint(r.URL.Query().Get("max_fps")); ok && hint < maxFPS {
		maxFPS = hint // the start payload may cap the rate (e.g. 5 for free-plan orgs)
	}
	// The watching rate never exceeds the active cap: a small max_fps hint
	// (e.g. 1) must slow the idle stream too, not just the active one.
	watchFPS := min(s.cfg.WatchFPS, maxFPS)
	actSess, _ := s.session.(SessionActivity)
	var lastViewerInput atomic.Int64 // unix nanos of the latest viewer input; 0 = none

	vc := s.claim(id, cancel)
	defer s.release(id, vc)
	defer func() {
		if vc.superseded.Load() {
			_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"superseded"}`))
			_ = conn.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, "superseded"))
		}
	}()
	if ctx.Err() != nil {
		return
	}

	atomic.AddInt64(&s.totalConns, 1)
	atomic.AddInt64(&s.activeConns, 1)
	s.logger.Printf("viewer connected: session=%s remote=%s", id, r.RemoteAddr)
	defer func() {
		atomic.AddInt64(&s.activeConns, -1)
		s.logger.Printf("viewer disconnected: session=%s remote=%s", id, r.RemoteAddr)
	}()

	// Wire contract step 1: one TEXT init frame before any BINARY frame.
	initBytes, err := NewInitMessage(id).Marshal()
	if err != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
	if err := conn.WriteMessage(websocket.TextMessage, initBytes); err != nil {
		return
	}

	holder := newFrameHolder()
	onFrameFor := func(epoch uint64) func(screencastFrame) {
		return func(f screencastFrame) {
			holder.set(epoch, f.jpeg)
		}
	}
	fsess, hasFileAttach := s.session.(FileAttachSession)
	csess, hasChooser := s.session.(FileChooserSession)
	var attachBusy atomic.Bool
	esess, hasEffects := s.session.(EffectDecisionSession)
	heldSession, hasHeldEffects := s.session.(HeldEffectSession)
	var effectBusy atomic.Bool
	tsess, hasTargets := s.session.(TargetSession)
	if mode, ok := s.session.(interface{ TracksTargets(string) bool }); ok {
		hasTargets = hasTargets && mode.TracksTargets(id)
	}
	var snap TargetSnapshot
	var cdp *cdpClient
	if hasTargets {
		snap, err = tsess.Targets(id)
		if err == nil && snap.ActiveWebSocketURL != "" {
			cdp, err = dialCDPURL(snap.ActiveWebSocketURL, onFrameFor(1), maxCDPMessageBytes)
		}
		// With no usable page (the only page is refused) nothing is attached;
		// the stream holds and tells the viewer, and attaches once there is one.
	} else {
		cdp, err = dialCDP(debugPort, onFrameFor(1))
	}
	if err != nil {
		s.logger.Printf("CDP attach failed for session=%s: %v", id, err)
		if !hasTargets {
			return
		}
	}
	// The reader goroutine and the writer loop share the current CDP client;
	// a page switch replaces it. Order matters on exit: stopScreencast
	// (politeness) first, Close (the real no-leak guarantee) last.
	var current atomic.Pointer[cdpClient]
	current.Store(cdp)
	defer func() {
		if c := current.Load(); c != nil {
			c.dismissDialog()
			c.stopScreencast()
			c.Close()
		}
	}()

	if cdp != nil {
		if err := cdp.startScreencast(s.cfg.Quality, s.cfg.MaxWidth, s.cfg.MaxHeight, s.cfg.EveryNth); err != nil {
			s.logger.Printf("startScreencast failed for session=%s: %v", id, err)
			if !hasTargets {
				return
			}
			holder.advance()
			current.Store(nil)
			cdp.Close()
			cdp = nil
		}
	}

	uiMessages := make(chan map[string]any, 4)
	type selectionReply struct {
		message map[string]any
		page    *cdpClient
	}
	selectionReplies := make(chan selectionReply, 2)
	resync := make(chan struct{}, 1)
	// Reader goroutine: viewer input -> CDP. Also detects viewer disconnect and
	// keeps the read deadline fresh via pong, so a dead viewer flips the session
	// out of "attached" within pongWait. It never writes to the viewer socket.
	go func() {
		conn.SetReadLimit(viewerReadLimit)
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))
		conn.SetPongHandler(func(string) error {
			return conn.SetReadDeadline(time.Now().Add(pongWait))
		})
		for {
			mt, data, rerr := conn.ReadMessage()
			if rerr != nil {
				cancel()
				return
			}
			if mt == websocket.TextMessage {
				if m, ok := parseInputMessage(data); ok {
					if !s.withViewer(vc, func() {}) {
						return
					}
					if recorder, ok := s.session.(RecordingInputSession); ok {
						recorder.PauseRecordingForInput(id)
					}
					// Any recognized input marks the viewer ACTIVE for the pacing
					// window, whether or not it has control (observing counts).
					lastViewerInput.Store(time.Now().UnixNano())
					if m.Type == InputTypeEffectDecision {
						// The human answers a held request while the agent
						// drives, so this needs the attached viewer, not
						// control. One decision at a time, off the reader.
						pushEffect := func(r EffectDecisionResult) {
							b, merr := json.Marshal(r)
							if merr != nil {
								return
							}
							var msg map[string]any
							if json.Unmarshal(b, &msg) != nil {
								return
							}
							select {
							case uiMessages <- msg:
							case <-ctx.Done():
							}
						}
						if !hasEffects {
							pushEffect(EffectDecisionResult{Type: EffectDecisionResultType, Error: "unsupported"})
							continue
						}
						if !effectBusy.CompareAndSwap(false, true) {
							pushEffect(EffectDecisionResult{Type: EffectDecisionResultType, Error: "busy"})
							continue
						}
						go func(m InputMessage) {
							defer effectBusy.Store(false)
							var reason string
							if !s.withViewer(vc, func() { reason = esess.DecideHeldEffect(id, m.EffectID, m.Decision == "allow") }) {
								return
							}
							if reason != "" {
								pushEffect(EffectDecisionResult{Type: EffectDecisionResultType, Error: reason})
								return
							}
							pushEffect(EffectDecisionResult{Type: EffectDecisionResultType, OK: true, EffectID: m.EffectID, Decision: m.Decision})
						}(m)
						continue
					}
					if m.Type == InputTypeDialogDecision {
						// Native dialogs block page input. The attached human can
						// answer one even while the agent holds page control.
						go func(m InputMessage) {
							result := DialogDecisionResult{Type: DialogDecisionResultType}
							if !s.withViewer(vc, func() {
								c := current.Load()
								if c == nil {
									result.Error = "page_unavailable"
								} else if reason := c.decideDialog(m.DialogID, m.Decision, m.PromptText); reason != "" {
									result.Error = reason
								} else {
									result.OK = true
								}
							}) {
								return
							}
							b, _ := json.Marshal(result)
							var msg map[string]any
							_ = json.Unmarshal(b, &msg)
							select {
							case uiMessages <- msg:
							case <-ctx.Done():
							}
						}(m)
						continue
					}
					controlled := false
					if !s.withViewer(vc, func() { controlled = s.session.ViewerHasControl(id) }) || !controlled {
						continue
					}
					switch m.Type {
					case InputTypeSelectionRead:
						c := current.Load()
						if c == nil {
							continue
						}
						var text, reason string
						stillControlled := false
						if !s.withViewer(vc, func() {
							if !s.session.ViewerHasControl(id) {
								return
							}
							text, reason = c.readSelection()
							stillControlled = s.session.ViewerHasControl(id) && current.Load() == c
						}) || !stillControlled {
							continue
						}
						msg := map[string]any{"type": SelectionResultType, "request_id": m.RequestID}
						if reason == "" {
							msg["ok"], msg["text"] = true, text
						} else {
							msg["error"] = reason
						}
						select {
						case selectionReplies <- selectionReply{message: msg, page: c}:
						case <-ctx.Done():
							return
						}
					case InputTypeSelectProbe, InputTypeSelect:
						c := current.Load()
						if c == nil {
							continue
						}
						var result map[string]any
						var err error
						if !s.withViewer(vc, func() { result, err = c.selectAt(m) }) {
							return
						}
						if err != nil {
							s.logger.Printf("viewer select failed: %v", err)
						}
						if result == nil {
							result = map[string]any{"type": "select_error", "message": "No selectable control at this point"}
						}
						if m.Type == InputTypeSelectProbe {
							result["probe_id"] = m.ProbeID
						}
						select {
						case uiMessages <- result:
						case <-ctx.Done():
							return
						}
					case InputTypeFileAttach:
						// Only a session that offers it handles it; any other
						// ignores the input. One attach at a time, off the
						// reader so pongs and input keep flowing.
						if !hasFileAttach {
							continue
						}
						push := func(r FileAttachResult) {
							b, merr := json.Marshal(r)
							if merr != nil {
								return
							}
							var msg map[string]any
							if json.Unmarshal(b, &msg) != nil {
								return
							}
							select {
							case uiMessages <- msg:
							case <-ctx.Done():
							}
						}
						if !attachBusy.CompareAndSwap(false, true) {
							push(FileAttachResult{Type: FileAttachResultType, Error: "busy"})
							continue
						}
						go func(m InputMessage) {
							defer attachBusy.Store(false)
							var reason string
							if !s.withViewer(vc, func() { reason = fsess.AttachStagedFile(ctx, id, m.BackendNodeID, m.StagedName) }) {
								return
							}
							if reason != "" {
								push(FileAttachResult{Type: FileAttachResultType, Error: reason})
								return
							}
							push(FileAttachResult{Type: FileAttachResultType, OK: true, StagedName: m.StagedName})
						}(m)
					case InputTypeTargetSwitch, InputTypeTargetClose:
						if !hasTargets {
							continue
						}
						var terr error
						if !s.withViewer(vc, func() {
							if m.Type == InputTypeTargetSwitch {
								terr = tsess.SwitchTarget(id, m.Target)
							} else {
								terr = tsess.CloseTarget(id, m.Target)
							}
						}) {
							return
						}
						if terr != nil {
							s.logger.Printf("viewer %s failed: %v", m.Type, terr)
						}
						select {
						case resync <- struct{}{}:
						default:
						}
					default:
						if !s.withViewer(vc, func() {
							if c := current.Load(); c != nil {
								s.dispatchInput(c, m)
							}
						}) {
							return
						}
					}
				}
			}
		}
	}()

	// Single writer: init above, then frames + pings here. gorilla panics on
	// concurrent writes, so no other goroutine writes to this socket.
	ping := time.NewTicker(pingPeriod)
	defer ping.Stop()
	firstFrameFallback := time.NewTimer(750 * time.Millisecond)
	defer firstFrameFallback.Stop()
	var targetTick <-chan time.Time
	var lastTargets []byte
	activeID := snap.Active
	var cdpDone <-chan struct{} // nil (blocks) while nothing is attached
	if cdp != nil {
		cdpDone = cdp.Done()
	}
	if hasTargets {
		t := time.NewTicker(targetPollPeriod)
		defer t.Stop()
		targetTick = t.C
		if !s.sendTargets(conn, snap, &lastTargets) {
			return
		}
	}

	var fileTick <-chan time.Time
	var lastFileChooser []byte
	if hasChooser {
		t := time.NewTicker(targetPollPeriod)
		defer t.Stop()
		fileTick = t.C
	}
	var heldTick <-chan time.Time
	var lastHeldEffects []byte
	if hasHeldEffects {
		t := time.NewTicker(targetPollPeriod)
		defer t.Stop()
		heldTick = t.C
	}
	// Pacing state, written only by this writer loop: when the last frame went
	// out, that frame's bytes (for identical-frame skipping), and the
	// trailing-frame timer that delivers the settled screen once motion stops.
	var lastSent time.Time
	var lastSentFrame []byte
	var paceTimer *time.Timer
	var paceTick <-chan time.Time
	defer func() {
		if paceTimer != nil {
			paceTimer.Stop()
		}
	}()

	// sendFrame writes one BINARY frame and records it for pacing and dedup.
	sendFrame := func(frame []byte) bool {
		_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
			return false
		}
		lastSent = time.Now()
		lastSentFrame = frame
		return true
	}

	// frameInterval is the minimum gap between sent frames at the current
	// speed: ACTIVE (viewer input within activeInputWindow, or an agent action
	// within agentActionWindow) runs at maxFPS, watching at WatchFPS.
	frameInterval := func() time.Duration {
		active := lastViewerInput.Load() != 0 && time.Since(time.Unix(0, lastViewerInput.Load())) <= activeInputWindow
		if !active && actSess != nil {
			if at, ok := actSess.LastActionAt(id); ok && time.Since(at) <= agentActionWindow {
				active = true
			}
		}
		fps := watchFPS
		if active {
			fps = maxFPS
		}
		if fps <= 0 {
			if active {
				fps = defaultMaxFPS
			} else {
				fps = defaultWatchFPS
			}
		}
		return time.Second / time.Duration(fps)
	}

	// sendFileChooser tells the viewer the pending chooser and staged files
	// when they differ from the last frame sent (always once, so a viewer
	// learns the node supports attach).
	sendFileChooser := func() bool {
		msg, ok := csess.FileChooser(id)
		if !ok {
			msg = FileChooserMessage{Type: FileChooserType, Staged: []StagedFileInfo{}}
		}
		b, merr := json.Marshal(msg)
		if merr != nil || bytes.Equal(b, lastFileChooser) {
			return true
		}
		_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
			return false
		}
		lastFileChooser = b
		return true
	}
	if hasChooser && !sendFileChooser() {
		return
	}
	// Send the current held set on attach and whenever it changes. Sending an
	// empty set clears an expired, denied or unavailable offer in the viewer.
	sendHeldEffects := func() bool {
		msg := heldSession.HeldEffects(id)
		b, merr := json.Marshal(msg)
		if merr != nil || bytes.Equal(b, lastHeldEffects) {
			return true
		}
		_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
			return false
		}
		lastHeldEffects = b
		return true
	}
	if hasHeldEffects && !sendHeldEffects() {
		return
	}
	var lastDialog []byte
	sendDialog := func() bool {
		msg := DialogMessage{Type: DialogType}
		if c := current.Load(); c != nil {
			msg = c.dialogSnapshot()
		}
		b, merr := json.Marshal(msg)
		if !msg.Pending && len(lastDialog) == 0 {
			return true
		}
		if merr != nil || bytes.Equal(b, lastDialog) {
			return true
		}
		_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
			return false
		}
		lastDialog = b
		return true
	}
	if !sendDialog() {
		return
	}
	// sendApprovals shows the viewer what each held request would send. It
	// stays quiet until the first request is held, then sends each change
	// (including the empty list once the last one is decided or expires). The
	// presentation is written to this connection only and never logged.
	asess, hasApprovals := s.session.(EffectApprovalSession)
	var lastHeld []byte
	sendApprovals := func() bool {
		if !hasApprovals {
			return true
		}
		var effects []effectguard.Approval
		var ok bool
		// A replaced viewer gets nothing more, even before its stream ends.
		if !s.withViewer(vc, func() { effects, ok = asess.HeldEffectApprovals(id) }) {
			return false
		}
		if !ok || effects == nil {
			effects = []effectguard.Approval{}
		}
		if len(effects) == 0 && len(lastHeld) == 0 {
			return true
		}
		b, merr := json.Marshal(HeldEffectsMessage{Type: HeldEffectsType, Effects: effects})
		if merr != nil || bytes.Equal(b, lastHeld) {
			return true
		}
		_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
			return false
		}
		lastHeld = b
		return true
	}
	dialogTick := time.NewTicker(200 * time.Millisecond)
	defer dialogTick.Stop()
	lastCaptureAvailable := true
	sendCaptureState := func() bool {
		c := current.Load()
		available := c != nil && !c.captureUnavailable.Load()
		if lastCaptureAvailable == available {
			return true
		}
		_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := conn.WriteJSON(map[string]any{"type": "capture_state", "available": available}); err != nil {
			return false
		}
		lastCaptureAvailable = available
		return true
	}
	if !sendCaptureState() {
		return
	}
	captureTick := time.NewTicker(400 * time.Millisecond)
	defer captureTick.Stop()

	// syncTargets reads the pages, tells the viewer about changes, and moves
	// the screencast to a new active page. It returns false when the viewer or
	// the browser is gone.
	failures := 0
	syncTargets := func(force bool) bool {
		next, err := tsess.Targets(id)
		if err != nil {
			// One slow or failed read must not end a healthy stream; a browser
			// that stays unreadable does.
			failures++
			return failures < maxTargetReadFailures
		}
		failures = 0
		if next.ActiveWebSocketURL == "" {
			// No usable page: detach BEFORE telling the viewer, so no input can
			// reach the refused page while the write is in flight.
			holder.advance()
			if old := current.Swap(nil); old != nil {
				old.dismissDialog()
				old.stopScreencast()
				old.Close()
			}
			activeID, cdpDone = next.Active, nil
			return s.sendTargets(conn, next, &lastTargets)
		}
		needsAttach := next.Active != activeID || force || current.Load() == nil
		var epoch uint64
		if needsAttach {
			// Detach first, including any old frames and input, so a failed
			// mask pass leaves the viewer waiting rather than on the old page.
			epoch = holder.advance()
			if old := current.Swap(nil); old != nil {
				old.dismissDialog()
				old.stopScreencast()
				old.Close()
			}
			cdpDone = nil
			activeID = next.Active
		}
		if !s.sendTargets(conn, next, &lastTargets) {
			return false
		}
		if needsAttach {
			nc, err := dialCDPURL(next.ActiveWebSocketURL, onFrameFor(epoch), maxCDPMessageBytes)
			if err != nil {
				s.logger.Printf("CDP switch failed for session=%s: %v", id, err)
				return true // retry on the next target poll
			}
			if err := nc.startScreencast(s.cfg.Quality, s.cfg.MaxWidth, s.cfg.MaxHeight, s.cfg.EveryNth); err != nil {
				s.logger.Printf("startScreencast failed for session=%s: %v", id, err)
				holder.advance()
				nc.Close()
				return true // retry without publishing an unverified frame
			}
			current.Store(nc)
			cdpDone = nc.Done()
			firstFrameFallback.Reset(750 * time.Millisecond)
		}
		return true
	}

	for {
		select {
		case <-captureTick.C:
			if !sendCaptureState() {
				return
			}
		case <-dialogTick.C:
			if !sendDialog() || !sendApprovals() {
				return
			}
		case msg := <-uiMessages:
			_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := conn.WriteJSON(msg); err != nil {
				return
			}
		case reply := <-selectionReplies:
			controlled := false
			if current.Load() != reply.page ||
				reply.page.unsafeCapture.Load() || reply.page.captureUnavailable.Load() ||
				!s.withViewer(vc, func() { controlled = s.session.ViewerHasControl(id) }) ||
				!controlled {
				continue
			}
			_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := conn.WriteJSON(reply.message); err != nil {
				return
			}
		case <-ctx.Done():
			return
		case <-cdpDone:
			// The page's socket closed. With target tracking it is usually a
			// popup that closed itself: the browser lists it for a moment
			// longer, so wait for the active page to change and move to the
			// opener rather than re-dialing the dying page. Without target
			// tracking, or when the browser itself is gone, tear down.
			if !hasTargets {
				return
			}
			deadline := time.Now().Add(targetCloseGrace)
			for {
				next, err := tsess.Targets(id)
				if err != nil {
					failures++
					if failures >= maxTargetReadFailures {
						return
					}
				} else {
					failures = 0
				}
				if (err == nil && next.Active != activeID) || time.Now().After(deadline) {
					break
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
			if !syncTargets(true) {
				return
			}
			select {
			case <-cdpDone:
				// No new page could be attached yet; back off before retrying.
				select {
				case <-ctx.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
			default:
			}
		case <-fileTick:
			if !sendFileChooser() {
				return
			}
		case <-heldTick:
			if !sendHeldEffects() {
				return
			}
		case <-targetTick:
			if !syncTargets(false) {
				return
			}
		case <-resync:
			if !syncTargets(false) {
				return
			}
		case <-firstFrameFallback.C:
			if _, seen := holder.current(); !seen {
				// Chrome may not emit a screencast event for a static page. Ask
				// for its current image once, without blocking the stream writer.
				c := current.Load()
				if c == nil {
					break
				}
				epoch, _ := holder.current()
				go func() {
					captureCtx, stop := context.WithTimeout(ctx, 5*time.Second)
					defer stop()
					image, err := c.captureFirstFrame(captureCtx, s.cfg.Quality)
					if err == nil && ctx.Err() == nil {
						holder.setFallback(epoch, image)
					}
				}()
			}
		case <-holder.signal:
			frame := holder.peek()
			if frame == nil {
				continue
			}
			if bytes.Equal(frame, lastSentFrame) {
				continue // byte-identical to the last frame sent: never resend
			}
			if wait := frameInterval() - time.Since(lastSent); !lastSent.IsZero() && wait > 0 {
				// Too soon: leave the frame in the holder (a newer one simply
				// overwrites it) and arm the trailing timer so the settled
				// screen still arrives once motion stops.
				if paceTimer != nil {
					paceTimer.Stop()
				}
				paceTimer = time.NewTimer(wait)
				paceTick = paceTimer.C
				continue
			}
			frame = holder.take()
			if frame == nil || bytes.Equal(frame, lastSentFrame) {
				continue
			}
			if !sendFrame(frame) {
				return
			}
			paceTick = nil
			if paceTimer != nil {
				paceTimer.Stop()
				paceTimer = nil
			}
		case <-paceTick:
			// The pacing interval passed: deliver the latest frame so a stream
			// that went quiet mid-motion still shows its settled screen.
			paceTick = nil
			frame := holder.take()
			if frame == nil || bytes.Equal(frame, lastSentFrame) {
				continue
			}
			if !sendFrame(frame) {
				return
			}
		case <-ping.C:
			_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// targetPollPeriod is how often the stream re-reads the session's pages, so a
// popup the page opens by itself reaches the viewer promptly.
const targetPollPeriod = 400 * time.Millisecond

// targetCloseGrace bounds how long the stream waits, after the active page's
// socket closes, for the session to move to another page.
const targetCloseGrace = 2 * time.Second

// maxTargetReadFailures is how many consecutive page-list reads may fail before
// the stream gives up on the session.
const maxTargetReadFailures = 5

// sendTargets writes the targets TEXT frame when it differs from the last one
// sent. It returns false on a write failure.
func (s *Server) sendTargets(conn *websocket.Conn, snap TargetSnapshot, last *[]byte) bool {
	msg := TargetsMessage{Type: TargetsType, Active: snap.Active, Targets: snap.Targets}
	if msg.Targets == nil {
		msg.Targets = []TargetInfo{}
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return true
	}
	if bytes.Equal(b, *last) {
		return true
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
	if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
		return false
	}
	*last = b
	return true
}

// parseMaxFPSHint decodes the optional max_fps hint a stream starter may carry
// on the stream start (citadel-cli#1631; e.g. the control plane sends 5 for
// free-plan orgs). Older starters send no hint, and anything unparseable or
// non-positive is ignored so the configured default stands.
func parseMaxFPSHint(v string) (int, bool) {
	if v == "" {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// dispatchInput routes one decoded viewer input message to CDP.
func (s *Server) dispatchInput(cdp *cdpClient, m InputMessage) {
	switch m.Type {
	case InputTypeMouse:
		_ = cdp.dispatchMouse(m)
	case InputTypeKey:
		_ = cdp.dispatchKey(m)
	case InputTypePaste:
		// The reader's live ViewerHasControl gate applies before this dispatch.
		// Insert literal text without consulting either browser's clipboard.
		_ = cdp.send("Input.insertText", map[string]any{"text": m.Text})
	}
}

// rejectViewer best-effort tells the viewer why it was refused, then lets the
// deferred Close drop the socket. The close code is a normal policy violation so
// a viewer can distinguish "no such session" from a transport error.
func (s *Server) rejectViewer(conn *websocket.Conn, reason string) {
	_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
	msg := websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason)
	_ = conn.WriteMessage(websocket.CloseMessage, msg)
}

// guardLocalhost wraps the stream route served by Server.Start (not the
// mountable StreamHandler, which has its own authenticated guard) with
// localhostRequestAllowed.
func (s *Server) guardLocalhost(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !localhostRequestAllowed(r) {
			s.logger.Printf("refused browser-origin or foreign-host request on localhost listener from %s", r.RemoteAddr)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// localhostRequestAllowed refuses browser-origin requests on every listener,
// including a session browser whose bridge address differs from the mesh IP.
// Origin-free requests on a loopback listener must have a Host of
// 127.0.0.1:<port> or localhost:<port>. An Origin-free remote mesh peer is
// accepted (the mesh is the trust boundary). A mesh listener dialed by the node
// ITSELF (remote IP == local IP,
// as a browser or a DNS-rebinding page on the node reaches it, citadel-cli#1872)
// is treated like a loopback request. A request with no recoverable local
// address -- missing, unparseable, or with a non-IP host -- fails closed (the
// guard applies).
func localhostRequestAllowed(r *http.Request) bool {
	// Browser WebSockets always carry Origin. A container bridge source cannot
	// be identified by comparing its remote address to the mesh listener IP.
	if len(r.Header.Values("Origin")) > 0 {
		return false
	}
	var la net.Addr
	if v, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		la = v
	}
	if la != nil {
		host, _, err := net.SplitHostPort(la.String())
		if err == nil {
			if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() && !isSelfDial(r, ip) {
				return true // Origin-free remote mesh peer
			}
		}
	}
	// The guard applies: loopback listener, mesh listener dialed by the node
	// itself, or a local address we cannot parse.
	if la == nil {
		return false // no local address: no port can be verified
	}
	_, port, err := net.SplitHostPort(la.String())
	if err != nil {
		return false // unparseable local address: fails closed
	}
	h := strings.ToLower(r.Host)
	return h == "127.0.0.1:"+port || h == "localhost:"+port
}

// isSelfDial reports whether the request's remote IP equals ip -- the peer is
// the node itself, not a remote mesh peer. An unparseable RemoteAddr is not a
// self-dial (real requests always carry one).
func isSelfDial(r *http.Request, ip net.IP) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	remote := net.ParseIP(host)
	return remote != nil && remote.Equal(ip)
}
