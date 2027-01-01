package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
	"github.com/gorilla/websocket"
)

const effectArmWait = 10 * time.Second
const effectAttributionWindow = 5 * time.Second

var errEffectWatcherUnavailable = errors.New("browser effect guard is unavailable")

var ErrEffectGuardUnavailable = errors.New("effect_guard_unavailable")
var ErrEffectPending = errors.New("effect_pending")
var ErrExternalProtocolProofRequired = errors.New("effect guard requires a native blocked external-protocol launch test on this host")

// Linux uses hostBlocksExternalProtocols after its native blocked-launch
// fixture. Windows enables its separately proven guard in cobrowse_runner_windows.go.
// Other hosts stay disabled.
// Tests of request interception substitute it without claiming host proof.
var externalProtocolLaunchProven = func() bool { return hostBlocksExternalProtocols }

// ErrEffectGuardGap requires the caller to use individual action approval.
var ErrEffectGuardGap = errors.New("browser effect guard cannot cover this page; use individual action approval")

// ErrEffectStartOffSite refuses a guarded start whose start URL is outside
// its granted sites; its first navigation would only ever be held.
var ErrEffectStartOffSite = errors.New("effect guard start URL must be on a granted site")

// checkEffectStartURL refuses a held-effects start whose start URL is not on
// one of its granted sites. An empty or about:blank start opens no site and
// passes. Sessions without granted sites are not checked.
func checkEffectStartURL(startURL string, sites map[string]struct{}) error {
	if sites == nil {
		return nil
	}
	trimmed := strings.TrimSpace(startURL)
	if trimmed == "" || strings.EqualFold(trimmed, "about:blank") {
		return nil
	}
	if !effectguard.GrantedSite(trimmed, sites) {
		return ErrEffectStartOffSite
	}
	return nil
}

type effectWatcher struct {
	ws      *websocket.Conn
	proxy   *browserurl.EgressGuard
	table   *effectguard.HeldTable
	session *cobrowseSession
	capture *networkCapture
	onFatal func()
	writeMu sync.Mutex
	acks    sync.Map
	nextID  atomic.Int64
	closed  atomic.Bool
	armed   atomic.Bool
	done    chan struct{}
	ready   chan struct{}
	failure chan error
}

type effectMessage struct {
	ID        int64           `json:"id"`
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     json.RawMessage `json:"error"`
}

type effectCommand struct {
	method     string
	session    string
	targetType string
	targetID   string
}

func startEffectWatcher(s *cobrowseSession, proc *cobrowseProc, proxy *browserurl.EgressGuard, onFatal func()) (*effectWatcher, error) {
	if proc == nil || proc.debugPort <= 0 || proc.browserID == "" || proxy == nil {
		return nil, errEffectWatcherUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), effectArmWait)
	defer cancel()
	wsURL, err := fetchCDPBrowserWSContext(ctx, proc.debugPort)
	if err != nil {
		return nil, fmt.Errorf("effect guard browser discovery: %w", err)
	}
	prefix := fmt.Sprintf("ws://127.0.0.1:%d/devtools/browser/", proc.debugPort)
	if !strings.HasPrefix(wsURL, prefix) || (proc.browserID != "" && wsURL != prefix+proc.browserID) {
		return nil, errCDPImpostor
	}
	ws, _, err := cdppipe.Dialer().DialContext(ctx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("effect guard browser attach: %w", err)
	}
	ws.SetReadLimit(1 << 20)
	table, err := effectguard.NewHeldTable(s.id)
	if err != nil {
		_ = ws.Close()
		return nil, err
	}
	w := &effectWatcher{ws: ws, proxy: proxy, table: table, session: s, capture: newNetworkCapture(), onFatal: onFatal, done: make(chan struct{}), ready: make(chan struct{}), failure: make(chan error, 1)}
	if _, err := w.send("Target.setAutoAttach", "", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true}); err != nil {
		w.Close()
		return nil, err
	}
	snapshotID, err := w.send("Target.getTargets", "", map[string]any{})
	if err != nil {
		w.Close()
		return nil, err
	}
	go w.readLoop(snapshotID)
	go w.expireLoop()
	select {
	case <-w.ready:
		if w.closed.Load() {
			return nil, errEffectWatcherUnavailable
		}
		s.mu.Lock()
		gap := s.effectGap
		s.mu.Unlock()
		if gap {
			w.Close()
			return nil, ErrEffectGuardGap
		}
		proxy.AllowTraffic()
		return w, nil
	case err := <-w.failure:
		w.Close()
		return nil, err
	case <-ctx.Done():
		w.Close()
		return nil, errors.New("browser effect guard did not arm before page load")
	}
}

func (w *effectWatcher) send(method, session string, params map[string]any) (int64, error) {
	if w.closed.Load() {
		return 0, errEffectWatcherUnavailable
	}
	id := w.nextID.Add(1)
	msg := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		msg["sessionId"] = session
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.closed.Load() {
		return 0, errEffectWatcherUnavailable
	}
	if err := w.ws.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return 0, err
	}
	if err := w.ws.WriteJSON(msg); err != nil {
		return 0, err
	}
	return id, nil
}

// sendAndAwait reports success only after Chrome acknowledges the exact
// continue or deny command. The server must not complete approval on a queued
// job or a socket write alone.
func (w *effectWatcher) sendAndAwait(method, session string, params map[string]any) error {
	if w.closed.Load() {
		return errEffectWatcherUnavailable
	}
	id := w.nextID.Add(1)
	ack := make(chan error, 1)
	w.acks.Store(id, ack)
	defer w.acks.Delete(id)
	msg := map[string]any{"id": id, "method": method, "sessionId": session, "params": params}
	w.writeMu.Lock()
	err := w.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err == nil {
		err = w.ws.WriteJSON(msg)
	}
	w.writeMu.Unlock()
	if err != nil {
		return err
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case err := <-ack:
		return err
	case <-w.done:
		return errEffectWatcherUnavailable
	case <-timer.C:
		return errEffectWatcherUnavailable
	}
}

func (w *effectWatcher) Close() {
	if !w.closed.CompareAndSwap(false, true) {
		return
	}
	w.closeResources()
}

func (w *effectWatcher) closeResources() {
	// A detached CDP Fetch domain can release paused traffic. Close the only
	// browser network route before detaching from the browser.
	w.proxy.Close()
	w.table.Drain()
	close(w.done)
	_ = w.ws.Close()
}

func (w *effectWatcher) fail(err error) {
	if !w.closed.CompareAndSwap(false, true) {
		return
	}
	select {
	case w.failure <- err:
	default:
	}
	w.closeResources()
	if w.armed.Load() && w.onFatal != nil {
		go w.onFatal()
	}
}

func (w *effectWatcher) expireLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case now := <-ticker.C:
			for _, p := range w.table.Expire(now) {
				if _, err := w.send("Fetch.failRequest", p.SessionID, map[string]any{"requestId": p.RequestID, "errorReason": "BlockedByClient"}); err != nil {
					w.fail(err)
					return
				}
			}
		}
	}
}

func (w *effectWatcher) readLoop(snapshotID int64) {
	pending := map[int64]effectCommand{snapshotID: {method: "Target.getTargets"}}
	rootFrame := make(map[string]string)
	targetType := make(map[string]string)
	sessionTarget := make(map[string]string)
	readyTargets := make(map[string]bool)
	requiredTargets := make(map[string]bool)
	snapshotReady := false
	maybeReady := func() {
		if !snapshotReady || len(requiredTargets) == 0 || w.armed.Load() {
			return
		}
		for id := range requiredTargets {
			if !readyTargets[id] {
				return
			}
		}
		w.session.mu.Lock()
		gap := w.session.effectGap
		w.session.mu.Unlock()
		if gap {
			w.fail(ErrEffectGuardGap)
			return
		}
		if w.armed.CompareAndSwap(false, true) {
			close(w.ready)
		}
	}
	for {
		_, raw, err := w.ws.ReadMessage()
		if err != nil {
			w.fail(errEffectWatcherUnavailable)
			return
		}
		var msg effectMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			w.fail(errEffectWatcherUnavailable)
			return
		}
		if msg.ID != 0 {
			if response, ok := w.acks.LoadAndDelete(msg.ID); ok {
				ack := response.(chan error)
				if len(msg.Error) != 0 {
					ack <- errEffectWatcherUnavailable
				} else {
					ack <- nil
				}
				continue
			}
			if command, ok := pending[msg.ID]; ok {
				delete(pending, msg.ID)
				if len(msg.Error) != 0 {
					w.fail(fmt.Errorf("browser effect guard command %s failed", command.method))
					return
				}
				switch command.method {
				case "Target.getTargets":
					var snapshot struct {
						TargetInfos []struct {
							TargetID string `json:"targetId"`
							Type     string `json:"type"`
							URL      string `json:"url"`
						} `json:"targetInfos"`
					}
					if json.Unmarshal(msg.Result, &snapshot) != nil {
						w.fail(errEffectWatcherUnavailable)
						return
					}
					for _, target := range snapshot.TargetInfos {
						if target.Type == "page" || target.Type == "iframe" {
							requiredTargets[target.TargetID] = true
						} else if !browserInternalPausedTarget(target.Type, target.URL) && target.Type != "browser" {
							w.fail(ErrEffectGuardGap)
							return
						}
					}
					snapshotReady = true
					maybeReady()
				case "Fetch.enable":
					// Fetch never pauses WebSocket or WebTransport traffic,
					// and the proxy cannot tell them from HTTPS once traffic is
					// allowed. Network events report them so the watcher can
					// fail closed (see effectChannelEvents).
					id, err := w.send("Network.enable", command.session, map[string]any{})
					if err != nil {
						w.fail(err)
						return
					}
					pending[id] = effectCommand{method: "Network.enable", session: command.session, targetType: command.targetType, targetID: command.targetID}
				case "Network.enable":
					// Best effort first line: ask the browser not to open these
					// channels at all. It is not tracked, because the event
					// backstop below does not depend on it.
					if _, err := w.send("Network.setBlockedURLs", command.session, map[string]any{"urls": effectBlockedChannelPatterns}); err != nil {
						w.fail(err)
						return
					}
					id, err := w.send("Page.getFrameTree", command.session, map[string]any{})
					if err != nil {
						w.fail(err)
						return
					}
					pending[id] = effectCommand{method: "Page.getFrameTree", session: command.session, targetType: command.targetType, targetID: command.targetID}
				case "Page.getFrameTree":
					var tree struct {
						FrameTree struct {
							Frame struct {
								ID string `json:"id"`
							} `json:"frame"`
						} `json:"frameTree"`
					}
					if json.Unmarshal(msg.Result, &tree) != nil || tree.FrameTree.Frame.ID == "" {
						w.fail(errEffectWatcherUnavailable)
						return
					}
					rootFrame[command.session] = tree.FrameTree.Frame.ID
					id, err := w.send("Runtime.runIfWaitingForDebugger", command.session, map[string]any{})
					if err != nil {
						w.fail(err)
						return
					}
					pending[id] = effectCommand{method: "Runtime.runIfWaitingForDebugger", session: command.session, targetType: command.targetType, targetID: command.targetID}
				case "Runtime.runIfWaitingForDebugger":
					readyTargets[command.targetID] = true
					maybeReady()
				}
			}
			continue
		}
		if _, uncovered := effectChannelEvents[msg.Method]; uncovered {
			// A channel the guard cannot hold was opened. Report the gap and
			// close the browser's only network route, which ends the session,
			// rather than let unheld data leave under an armed status.
			w.session.mu.Lock()
			w.session.effectGap = true
			w.session.effectGapReason = "unsupported browser channel: " + msg.Method
			w.session.mu.Unlock()
			w.fail(fmt.Errorf("%w: %s", ErrEffectGuardGap, msg.Method))
			return
		}
		if strings.HasPrefix(msg.Method, "Network.") {
			// Passive: no other Network event takes part in a guard decision.
			w.capture.observe(msg.SessionID, msg.Method, msg.Params)
			continue
		}
		switch msg.Method {
		case "Target.attachedToTarget":
			var p struct {
				SessionID  string `json:"sessionId"`
				TargetInfo struct {
					TargetID string `json:"targetId"`
					Type     string `json:"type"`
					URL      string `json:"url"`
				} `json:"targetInfo"`
			}
			if json.Unmarshal(msg.Params, &p) != nil || p.SessionID == "" {
				w.fail(errEffectWatcherUnavailable)
				return
			}
			targetType[p.SessionID] = p.TargetInfo.Type
			sessionTarget[p.SessionID] = p.TargetInfo.TargetID
			if p.TargetInfo.Type != "page" && p.TargetInfo.Type != "iframe" {
				if browserInternalPausedTarget(p.TargetInfo.Type, p.TargetInfo.URL) {
					// Browser-owned UI and extension targets remain paused. A web
					// page cannot create a target on either internal scheme.
					continue
				}
				// A dedicated worker has no Fetch domain on supported browsers.
				// Leaving it paused prevents an effect from escaping interception.
				w.session.mu.Lock()
				w.session.effectGap = true
				targetURL := &url.URL{}
				if parsed, err := url.Parse(p.TargetInfo.URL); err == nil {
					targetURL = parsed
				}
				w.session.effectGapReason = fmt.Sprintf("unsupported browser target %q at scheme %q", p.TargetInfo.Type, targetURL.Scheme)
				w.session.mu.Unlock()
				continue
			}
			if w.armed.Load() {
				// A popup or out-of-process iframe attached after arming. Its
				// later requests are paused, but nothing yet proves its first
				// request was, so the session reports the gap and refuses
				// further input actions instead of claiming full coverage.
				w.session.mu.Lock()
				w.session.effectGap = true
				w.session.effectGapReason = "target attached after guard armed"
				w.session.mu.Unlock()
			}
			requiredTargets[p.TargetInfo.TargetID] = true
			id, err := w.send("Target.setAutoAttach", p.SessionID, map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true})
			if err != nil {
				w.fail(err)
				return
			}
			pending[id] = effectCommand{method: "Target.setAutoAttach"}
			id, err = w.send("Fetch.enable", p.SessionID, map[string]any{"patterns": []map[string]string{{"urlPattern": "*", "requestStage": "Request"}}})
			if err != nil {
				w.fail(err)
				return
			}
			pending[id] = effectCommand{method: "Fetch.enable", session: p.SessionID, targetType: p.TargetInfo.Type, targetID: p.TargetInfo.TargetID}
		case "Target.detachedFromTarget":
			var p struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(msg.Params, &p) != nil || p.SessionID == "" {
				w.fail(errEffectWatcherUnavailable)
				return
			}
			delete(rootFrame, p.SessionID)
			delete(targetType, p.SessionID)
			w.capture.detach(p.SessionID)
			delete(requiredTargets, sessionTarget[p.SessionID])
			delete(sessionTarget, p.SessionID)
			maybeReady()
		case "Fetch.requestPaused":
			var p struct {
				RequestID    string `json:"requestId"`
				FrameID      string `json:"frameId"`
				ResourceType string `json:"resourceType"`
				Request      struct {
					Method      string                     `json:"method"`
					URL         string                     `json:"url"`
					PostData    string                     `json:"postData"`
					HasPostData bool                       `json:"hasPostData"`
					Headers     map[string]json.RawMessage `json:"headers"`
				} `json:"request"`
			}
			if json.Unmarshal(msg.Params, &p) != nil || p.RequestID == "" {
				w.fail(errEffectWatcherUnavailable)
				return
			}
			root, known := rootFrame[msg.SessionID]
			facts := effectguard.RequestFacts{
				Method: p.Request.Method, URL: p.Request.URL, ResourceType: p.ResourceType,
				ContentType:   effectContentType(p.Request.Headers),
				HasBody:       p.Request.HasPostData || p.Request.PostData != "",
				TopLevel:      p.ResourceType == "Document" && targetType[msg.SessionID] == "page" && p.FrameID == root,
				TopLevelKnown: known && p.FrameID != "" && p.ResourceType != "", GrantedSites: w.session.effectSites,
			}
			params := map[string]any{"requestId": p.RequestID}
			w.session.mu.Lock()
			viewerHasControl := w.session.viewerHasControlLocked()
			humanUntil := w.session.effectHumanUntil
			w.session.mu.Unlock()
			decision := effectguard.Classify(facts)
			if passHumanApprovedEffect(viewerHasControl, humanUntil, time.Now(), decision) {
				// The human drives: their own requests are not held. A request
				// the classifier refuses (ping, reports, non-web schemes) stays
				// refused, so a timer planted before the handoff cannot use it.
				// Held requests still go out unheld in this window; that is the
				// documented cost of handing control to a person.
				if _, err := w.send("Fetch.continueRequest", msg.SessionID, params); err != nil {
					w.fail(err)
					return
				}
				continue
			}
			switch decision {
			case effectguard.Allow:
				if _, err := w.send("Fetch.continueRequest", msg.SessionID, params); err != nil {
					w.fail(err)
					return
				}
			case effectguard.Refuse:
				params["errorReason"] = "BlockedByClient"
				if _, err := w.send("Fetch.failRequest", msg.SessionID, params); err != nil {
					w.fail(err)
					return
				}
			case effectguard.Hold:
				now := time.Now()
				_, err := w.table.Hold(effectguard.PausedRequest{SessionID: msg.SessionID, RequestID: p.RequestID}, facts, []byte(p.Request.PostData), w.generation(), now, w.attributed(now))
				if err != nil {
					params["errorReason"] = "BlockedByClient"
					if _, sendErr := w.send("Fetch.failRequest", msg.SessionID, params); sendErr != nil {
						w.fail(sendErr)
						return
					}
				}
			}
		}
	}
}

func effectContentType(headers map[string]json.RawMessage) string {
	var contentType string
	found := false
	for name, raw := range headers {
		if !strings.EqualFold(name, "Content-Type") {
			continue
		}
		if found || json.Unmarshal(raw, &contentType) != nil {
			return ""
		}
		found = true
	}
	return contentType
}

func (w *effectWatcher) generation() uint64 {
	w.session.mu.Lock()
	defer w.session.mu.Unlock()
	return w.session.generation
}

func (s *cobrowseSession) noteEffectDispatch() {
	s.mu.Lock()
	if s.effectWatcher != nil {
		s.effectActionUntil = time.Now().Add(effectAttributionWindow)
		if s.effectApproval == "human" {
			s.effectHumanUntil = s.effectActionUntil
		}
	}
	s.mu.Unlock()
}

// beginEffectAction refuses before browser input when a requested guard is not
// armed or another effect awaits a human. The caller holds actionMu until the
// action returns so its approval cannot be borrowed by a concurrent job.
func (s *cobrowseSession) beginEffectAction(approval string) error {
	if approval != "" && approval != "effect_guard" && approval != "human" {
		return fmt.Errorf("unsupported browser action approval %q", approval)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.effectWanted {
		if approval == "effect_guard" {
			return ErrEffectGuardUnavailable
		}
		return nil
	}
	w := s.effectWatcher
	if w == nil || w.closed.Load() || !w.armed.Load() || s.effectGap {
		return ErrEffectGuardUnavailable
	}
	if len(w.table.List(time.Now())) != 0 {
		return ErrEffectPending
	}
	if approval == "" {
		approval = "effect_guard"
	}
	s.effectApproval = approval
	if approval != "human" {
		s.effectHumanUntil = time.Time{}
	}
	return nil
}

func (s *cobrowseSession) endEffectAction() {
	s.mu.Lock()
	s.effectApproval = ""
	s.mu.Unlock()
}

func (w *effectWatcher) attributed(now time.Time) bool {
	w.session.mu.Lock()
	defer w.session.mu.Unlock()
	return now.Before(w.session.effectActionUntil)
}

func passHumanApprovedEffect(viewerHasControl bool, humanUntil, now time.Time, decision effectguard.Decision) bool {
	return decision != effectguard.Refuse && (viewerHasControl || now.Before(humanUntil))
}

func (w *effectWatcher) denyHeld() {
	for _, p := range w.table.Drain() {
		if _, err := w.send("Fetch.failRequest", p.SessionID, map[string]any{"requestId": p.RequestID, "errorReason": "BlockedByClient"}); err != nil {
			w.fail(err)
			return
		}
	}
}

// effectChannelEvents are browser channels Fetch cannot pause. Any of them in
// a held-effects session ends the session (fail closed).
var effectChannelEvents = map[string]struct{}{
	"Network.webSocketCreated":    {},
	"Network.webTransportCreated": {},
}

// effectBlockedChannelPatterns asks the browser not to open those channels.
var effectBlockedChannelPatterns = []string{"ws://*", "wss://*"}

func browserInternalPausedTarget(targetType, rawURL string) bool {
	if targetType == "page" || targetType == "iframe" {
		return false
	}
	u, err := url.Parse(rawURL)
	return err == nil && u.Hostname() != "" && (u.Scheme == "chrome" || u.Scheme == "chrome-extension")
}

// ErrEffectNoViewer refuses a decision that does not come from an attached
// viewer.
var ErrEffectNoViewer = errors.New("held effect decision requires an attached viewer")

// ViewerHeldEffects returns a separate preview only while the current session
// has an attached viewer and a healthy guard. SessionStatus and audit never
// call this method and retain their origin-only held summaries.
func (m *CobrowseSessionManager) ViewerHeldEffects(sessionID string) (out []effectguard.ViewerHeldRequest, ok bool) {
	ok = m.withViewerHeldTable(sessionID, func(t *effectguard.HeldTable, generation uint64) {
		out = t.ViewerList(time.Now(), generation)
	})
	return out, ok
}

// withViewerHeldTable is the one gate for everything the viewer is shown about
// held requests. It runs read under the session lock, and only while a viewer
// is attached, the browser is running and the guard is armed with no gap.
func (m *CobrowseSessionManager) withViewerHeldTable(sessionID string, read func(*effectguard.HeldTable, uint64)) bool {
	m.mu.Lock()
	s := m.sessions[sessionID]
	m.mu.Unlock()
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.effectWatcher
	if s.state != SessionAttached || s.proc == nil || s.effectGap || s.explicitHandoff || w == nil || w.closed.Load() || !w.armed.Load() {
		return false
	}
	select {
	case <-s.proc.exited:
		return false
	default:
	}
	read(w.table, s.generation)
	return true
}

// HumanDecideEffect resolves a browser-paused request from the viewer stream.
// It requires an attached viewer and the current browser generation.
func (m *CobrowseSessionManager) HumanDecideEffect(sessionID, effectID string, allow bool) error {
	return m.decideEffect(sessionID, effectID, allow, true)
}

// ServerDecideEffect is reached only through a bound node-stream job. The
// server must have authenticated the human approval before dispatching it.
// It permits a phone decision without requiring a viewer connection.
func (m *CobrowseSessionManager) ServerDecideEffect(sessionID, effectID string, allow bool) error {
	return m.decideEffect(sessionID, effectID, allow, false)
}

func (m *CobrowseSessionManager) decideEffect(sessionID, effectID string, allow, requireViewer bool) error {
	m.mu.Lock()
	s := m.sessions[sessionID]
	m.mu.Unlock()
	if s == nil {
		return effectguard.ErrHeldUnavailable
	}
	s.actionMu.Lock()
	defer s.actionMu.Unlock()
	m.mu.Lock()
	current := m.sessions[sessionID] == s
	m.mu.Unlock()
	if !current {
		return effectguard.ErrHeldUnavailable
	}
	s.mu.Lock()
	w, generation, state := s.effectWatcher, s.generation, s.state
	if w == nil || w.closed.Load() || s.proc == nil || s.explicitHandoff {
		s.mu.Unlock()
		return effectguard.ErrHeldUnavailable
	}
	if state != SessionRunning && state != SessionAttached {
		s.mu.Unlock()
		return effectguard.ErrHeldUnavailable
	}
	if requireViewer && state != SessionAttached {
		s.mu.Unlock()
		return ErrEffectNoViewer
	}
	p, err := w.table.Decide(effectID, generation, time.Now())
	s.mu.Unlock()
	if err != nil {
		return err
	}
	method := "Fetch.failRequest"
	params := map[string]any{"requestId": p.RequestID, "errorReason": "BlockedByClient"}
	if allow {
		method = "Fetch.continueRequest"
		delete(params, "errorReason")
	}
	// The CDP write runs with no manager or session lock held, so a slow
	// browser stalls only this decision. The effect was already removed from
	// the table, so it cannot be decided twice.
	var sendErr error
	if requireViewer {
		_, sendErr = w.send(method, p.SessionID, params)
	} else {
		sendErr = w.sendAndAwait(method, p.SessionID, params)
	}
	if sendErr != nil {
		w.fail(sendErr)
		return errEffectWatcherUnavailable
	}
	return nil
}

// HeldEffectApprovals returns the viewer-only presentation (path with query,
// field values with credentials masked, all bounded) of the session's live
// held requests. It answers only through
// withViewerHeldTable, the gate ViewerHeldEffects uses, and its only caller is the viewer stream adapter
// (TestOnlyTheViewerStreamReadsEffectApprovals). The result must not be
// logged, audited or stored; session status keeps the origin-only summary.
func (m *CobrowseSessionManager) HeldEffectApprovals(sessionID string) (out []effectguard.Approval, ok bool) {
	ok = m.withViewerHeldTable(sessionID, func(t *effectguard.HeldTable, generation uint64) {
		out = t.Approvals(time.Now(), generation)
	})
	return out, ok
}

// EffectDecisionFailureReason maps a HumanDecideEffect error to a fixed code
// the viewer may see. It never echoes an effect id, URL or browser text.
func EffectDecisionFailureReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrEffectNoViewer):
		return "no_viewer"
	case errors.Is(err, effectguard.ErrHeldUnavailable):
		return "unknown_effect"
	case errors.Is(err, errEffectWatcherUnavailable):
		return "guard_unavailable"
	default:
		return "decision_failed"
	}
}
