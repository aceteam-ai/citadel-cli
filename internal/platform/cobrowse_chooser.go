// File-chooser interception for co-browse sessions (citadel-cli#1721).
//
// A page that opens a file chooser in a session without a rendered dialog gets
// nothing: neither a person nor a script can answer it. The watcher keeps one
// extra CDP connection with Page.setInterceptFileChooserDialog on, records
// the chooser a page opens (Page.fileChooserOpened) in the session status,
// and clears it when the input is filled through set_file_input or the page
// navigates. It never fills anything itself: choosing a file is the caller's
// decision.
//
// A tracking session (local mode, citadel-cli#1738 S3) is watched too: the
// watcher attaches to the session's ACTIVE page, redials when the active
// target switches or closes, and keys the pending chooser by target id with a
// generation counter as its chooser id. A chooser whose frame origin differs
// from the top page's is recorded with cross_site so a later attach can
// refuse it (design decision 8).
package platform

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
	"github.com/gorilla/websocket"
)

// FileChooserPending is a file chooser a page opened and nobody has answered.
type FileChooserPending struct {
	// BackendNodeID names the input. An approved set_file_input fill passes it
	// as backend_node_id together with chooser_id, target_id and
	// staged_sha256, on a page-tracking session; selector fills need none.
	BackendNodeID int `json:"backend_node_id"`
	// Multiple is true when the input accepts more than one file.
	Multiple bool `json:"multiple"`
	// FrameID is the frame whose input opened the chooser.
	FrameID string `json:"frame_id,omitempty"`
	// OpenedAt is when the node saw the chooser open (RFC 3339, UTC).
	OpenedAt string `json:"opened_at,omitempty"`
	// TargetID names the page target the chooser was opened on. The watcher
	// attaches to one target at a time, so this is the page it watched; the
	// pending chooser is cleared when that page stops being the active one.
	TargetID string `json:"target_id,omitempty"`
	// ChooserID is the session-wide chooser generation: every chooser a
	// session records gets the next value, so a stale id can never match a
	// newer chooser (citadel-cli#1738 S3).
	ChooserID uint64 `json:"chooser_id,omitempty"`
	// FrameURL is the owning frame's URL as the browser reported it
	// (Page.getFrameTree, url plus urlFragment) shortly after the chooser
	// opened. Empty until that read returns. The human attach path compares it
	// with the frame's URL just before dispatch. The JSON tag keeps it out of
	// status results, but a page-tracking session's viewer gets the full URL
	// (query and fragment included) in the file_chooser frame's frame_url.
	FrameURL string `json:"-"`
	// LoaderID is the owning frame's loaderId as the browser reported it with
	// the frame URL. A same-URL reload changes it, which the URL alone would
	// miss. Never serialized, like FrameURL.
	LoaderID string `json:"-"`
	// CrossSite marks a chooser whose frame origin differs from the top
	// page's (design decision 8): the local attach path refuses it with a
	// clear reason. Origin here means scheme plus host:port; a sandboxed
	// iframe with an opaque origin is NOT detected as cross-site. It is set
	// fail-closed at record time for any subframe chooser (a non-empty
	// FrameID) and cleared only once the frame tree proves the chooser's
	// frame is the top page's own frame or shares its origin, so an unknown
	// origin, a missing frame-tree reply, or a frame the tree did not report
	// all stay cross-site. OwnerAttachStagedFile refuses on cross_site, an
	// empty FrameURL or LoaderID, and a TargetID that is not the active target.
	CrossSite bool `json:"cross_site,omitempty"`
}

// frameTreeInfo is one frame's browser-side id, URL and loader id, as
// reported by Page.getFrameTree.
type frameTreeInfo struct {
	id       string
	url      string
	loaderID string
	found    bool
}

// chooserMaxMessageBytes bounds one CDP message read by the watcher.
const chooserMaxMessageBytes = 1 << 20

// browserAlive reports whether this session still owns a running browser on
// port.
func (s *cobrowseSession) browserAlive(port int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc == nil || s.proc.debugPort != port {
		return false
	}
	select {
	case <-s.proc.exited:
		return false
	default:
		return true
	}
}

// chooserReconnectDelay is the pause before the watcher redials a page after
// its connection drops, and the poll interval of a tracked watcher's
// active-page check. It is a variable so tests need not sleep, held
// atomically because the tracked watcher reads it while a test may replace
// it.
var chooserReconnectDelay atomic.Int64

func init() { chooserReconnectDelay.Store(int64(time.Second)) }

// chooserDelay returns the current reconnect/poll delay.
func chooserDelay() time.Duration { return time.Duration(chooserReconnectDelay.Load()) }

// handleChooserEvent applies one CDP event to the pending chooser. targetID
// names the page target the event came from, so the recorded chooser is keyed
// by it. It is the whole state machine, split out so tests can drive it
// without a browser. It returns the chooser a fileChooserOpened event
// recorded (nil otherwise), so the watcher can ask the browser for that
// chooser's frame URL.
func (s *cobrowseSession) handleChooserEvent(method string, params map[string]any, targetID string) *FileChooserPending {
	switch method {
	case "Page.fileChooserOpened":
		id, ok := params["backendNodeId"].(float64)
		if !ok || id <= 0 {
			return nil
		}
		mode, _ := params["mode"].(string)
		frame, _ := params["frameId"].(string)
		s.mu.Lock()
		// A tracked watcher keys its connection to the active page: an event
		// that arrives on a page it no longer watches (the active target
		// switched while the old connection was still open) is dropped.
		if s.watchTarget != "" && targetID != s.watchTarget {
			s.mu.Unlock()
			return nil
		}
		s.chooserGen++
		p := &FileChooserPending{
			FrameID:       frame,
			BackendNodeID: int(id),
			Multiple:      mode == "selectMultiple",
			OpenedAt:      time.Now().UTC().Format(time.RFC3339),
			TargetID:      targetID,
			ChooserID:     s.chooserGen,
			// Fail closed from record time: a subframe chooser is cross-site
			// until the frame tree proves otherwise, so a chooser read before
			// any tree reply (or with no reply at all) is already marked.
			CrossSite: frame != "",
		}
		s.chooser = p
		s.mu.Unlock()
		return p
	case "Page.frameNavigated":
		// A navigation of the main frame (it has no parentId), or of the
		// chooser's own frame, clears the pending chooser: the input that
		// opened it is gone (citadel-cli#1738 S3). A navigation of any other
		// frame leaves it pending.
		fr, ok := params["frame"].(map[string]any)
		if !ok {
			return nil
		}
		_, sub := fr["parentId"]
		fid, _ := fr["id"].(string)
		s.mu.Lock()
		cur := s.chooser
		s.mu.Unlock()
		if !sub || (cur != nil && fid != "" && fid == cur.FrameID) {
			s.clearChooser()
		}
	}
	return nil
}

// setChooserFrameInfo records the browser-reported frame URL, loader id and
// origin flag on p, but only while p is still the pending chooser: a newer
// chooser or a clear wins. A subframe chooser was marked cross_site at
// record time (fail closed); this clears the flag only when the frame tree
// proves the chooser's frame is the top page's own frame, or that every frame
// on the ancestor chain from the root down to the chooser's frame shares the
// top page's origin (scheme plus host:port). A cross-origin ancestor, an
// unknown origin, a chain the tree did not report, a failed or missing reply
// - all leave the fail-closed flag set, even when the chooser's own frame
// happens to share the root's origin.
func (s *cobrowseSession) setChooserFrameInfo(p *FileChooserPending, info, root frameTreeInfo, path []frameTreeInfo) {
	s.mu.Lock()
	if s.chooser != p {
		s.mu.Unlock()
		return
	}
	p.FrameURL = info.url
	p.LoaderID = info.loaderID
	// A chooser with no frame id is the top page's own: never cross-site.
	if p.FrameID == "" {
		s.mu.Unlock()
		return
	}
	// The chooser frame is the root frame's own: never cross-site.
	if root.found && root.id != "" && p.FrameID == root.id {
		p.CrossSite = false
		s.mu.Unlock()
		return
	}
	// Otherwise the flag clears only when the tree reports the whole ancestor
	// chain from the root to the chooser frame and every frame on it shares
	// the root's origin. A frame with an unknown or different origin, or a
	// chain the tree did not report, fails closed.
	rootOrigin := originOf(root.url)
	clear := len(path) > 0
	for _, fr := range path {
		if o := originOf(fr.url); o == "" || o != rootOrigin {
			clear = false
			break
		}
	}
	p.CrossSite = !clear
	s.mu.Unlock()
}

// frameInfoFromTree finds frameID in a Page.getFrameTree result and returns
// its id, URL and loaderId; root describes the main frame (the top page), so
// a caller can tell whether the chooser's frame is the top page and compare
// the two origins. path is the ancestor chain from the root frame down to the
// chooser frame (inclusive), so a caller can fail closed on a cross-origin
// ancestor even when the chooser's own frame shares the root's origin. No page
// script is involved, so a page cannot influence what is recorded.
func frameInfoFromTree(tree map[string]any, frameID string) (info, root frameTreeInfo, path []frameTreeInfo) {
	node, _ := tree["frameTree"].(map[string]any)
	if node != nil {
		if fr, ok := node["frame"].(map[string]any); ok {
			id, _ := fr["id"].(string)
			u, _ := fr["url"].(string)
			frag, _ := fr["urlFragment"].(string)
			l, _ := fr["loaderId"].(string)
			root = frameTreeInfo{id: id, url: u + frag, loaderID: l, found: true}
		}
	}
	info, path = walkFrameTree(node, frameID)
	return info, root, path
}

// walkFrameTree finds frameID in a frame-tree subtree and returns that frame
// together with the path from this node down to it (inclusive). It returns a
// nil path when the frame is not in the subtree, so a caller can tell "not
// found" from "found" and fail closed on the former.
func walkFrameTree(n map[string]any, frameID string) (frameTreeInfo, []frameTreeInfo) {
	if n == nil {
		return frameTreeInfo{}, nil
	}
	var self frameTreeInfo
	if fr, ok := n["frame"].(map[string]any); ok {
		id, _ := fr["id"].(string)
		u, _ := fr["url"].(string)
		frag, _ := fr["urlFragment"].(string)
		l, _ := fr["loaderId"].(string)
		self = frameTreeInfo{id: id, url: u + frag, loaderID: l, found: true}
		if id == frameID {
			return self, []frameTreeInfo{self}
		}
	}
	kids, _ := n["childFrames"].([]any)
	for _, k := range kids {
		km, _ := k.(map[string]any)
		if info, path := walkFrameTree(km, frameID); path != nil {
			return info, append([]frameTreeInfo{self}, path...)
		}
	}
	return frameTreeInfo{}, nil
}

// chooserTreeIDBase keeps the watcher's getFrameTree request ids apart from
// its two setup calls.
const chooserTreeIDBase = 100

func (s *cobrowseSession) clearChooser() {
	s.mu.Lock()
	s.chooser = nil
	s.mu.Unlock()
}

// clearChooserFor clears the pending chooser when it is for the node just
// filled. A different node leaves it pending.
func (s *cobrowseSession) clearChooserFor(backendNodeID int) {
	s.mu.Lock()
	if s.chooser != nil && backendNodeID != 0 && s.chooser.BackendNodeID == backendNodeID {
		s.chooser = nil
	}
	s.mu.Unlock()
}

// startChooserWatch starts the chooser watcher for a session. A node-wide
// session watches its first page; a tracking session (local mode) follows the
// active page (citadel-cli#1738 S3).
func (s *cobrowseSession) startChooserWatch(port int) {
	if port == 0 {
		return
	}
	s.mu.Lock()
	if s.watchStop != nil || s.watchStopped {
		s.mu.Unlock()
		return
	}
	tracking := s.tracking
	stop := make(chan struct{})
	s.watchStop = stop
	s.mu.Unlock()
	// The console capture (cobrowse_console.go) lives exactly as long.
	go s.watchConsole(port, stop)
	go func() {
		if tracking {
			s.watchChooserTracked(port, stop)
			return
		}
		s.watchChooser(port, stop)
	}()
}

func (s *cobrowseSession) stopChooserWatch() {
	// Mark first, so a start that arrives after any stop is a no-op even when
	// the once below has already been used.
	s.mu.Lock()
	s.watchStopped = true
	s.mu.Unlock()
	s.watchOnce.Do(func() {
		s.mu.Lock()
		stop := s.watchStop
		s.watchStop = nil
		s.chooser = nil
		s.mu.Unlock()
		if stop != nil {
			close(stop)
		}
		s.console.close()
	})
}

func (s *cobrowseSession) watchChooser(port int, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		if !s.browserAlive(port) {
			return
		}
		s.watchChooserOnce(port, stop)
		select {
		case <-stop:
			return
		case <-time.After(chooserDelay()):
		}
	}
}

// watchChooserOnce dials the page once and reads events until the connection
// drops or the session stops.
func (s *cobrowseSession) watchChooserOnce(port int, stop <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	ws, targetID, err := s.dialChooserTarget(ctx, port)
	if err != nil {
		return
	}
	defer ws.Close()
	go func() { <-ctx.Done(); _ = ws.Close() }()
	if err := chooserSetup(ws); err != nil {
		return
	}
	s.readChooserEvents(ws, targetID)
}

// dialChooserTarget verifies this session's browser on port and dials its
// first page with interception on. It is the node-wide (untracked) attach.
func (s *cobrowseSession) dialChooserTarget(ctx context.Context, port int) (*websocket.Conn, string, error) {
	// Only ever attach to THIS session's browser: a dead port may be reused
	// by a later session's browser.
	s.mu.Lock()
	want := ""
	if s.proc != nil {
		want = s.proc.browserID
	}
	s.mu.Unlock()
	// No attach until the browser's id is known: the id is recorded at launch,
	// and without it nothing proves this port still answers for this session.
	if want == "" {
		return nil, "", errNoBrowserID
	}
	if err := verifyCDPBrowserID(port, want); err != nil {
		return nil, "", err
	}
	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	defer dcancel()
	target, err := pickTargetContext(dctx, port)
	if err != nil {
		return nil, "", err
	}
	ws, _, err := cdppipe.Dialer().DialContext(dctx, target.WebSocketDebuggerURL, nil)
	if err != nil {
		return nil, "", err
	}
	return ws, target.ID, nil
}

// errNoBrowserID is the sentinel for "this session's browser id is not known
// yet", so nothing attaches without a verified browser.
var errNoBrowserID = errors.New("browser id unknown")

// chooserSetup sends the watcher's two page calls: enable Page events, and
// intercept the file chooser dialog so it never renders.
func chooserSetup(ws *websocket.Conn) error {
	// Only small events arrive here; a stricter bound than the viewer stream's
	// 64 MiB screencast budget.
	ws.SetReadLimit(chooserMaxMessageBytes)
	for i, m := range []string{"Page.enable", "Page.setInterceptFileChooserDialog"} {
		params := map[string]any{}
		if i == 1 {
			params["enabled"] = true
		}
		_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := ws.WriteJSON(map[string]any{"id": i + 1, "method": m, "params": params}); err != nil {
			return err
		}
	}
	return nil
}

// readChooserEvents reads the watcher's CDP events until the connection
// drops, recording choosers on targetID and their frame data. targetID keys
// the pending chooser: the page this connection is attached to.
func (s *cobrowseSession) readChooserEvents(ws *websocket.Conn, targetID string) {
	// A chooser opened before this connection is not known: start clean.
	s.clearChooser()
	// getFrameTree requests in flight, by request id, each for the chooser that
	// asked.
	trees := map[int]*FileChooserPending{}
	nextTree := chooserTreeIDBase
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
			Result map[string]any `json:"result"`
		}
		if json.Unmarshal(raw, &msg) != nil {
			continue
		}
		if msg.Method == "" {
			// A reply to one of our frame-tree reads. A failed or missing one
			// leaves FrameURL empty, which the human attach refuses, and marks a
			// subframe chooser cross_site (fail closed).
			if p, ok := trees[msg.ID]; ok {
				delete(trees, msg.ID)
				info, root, path := frameInfoFromTree(msg.Result, p.FrameID)
				s.setChooserFrameInfo(p, info, root, path)
			}
			continue
		}
		if p := s.handleChooserEvent(msg.Method, msg.Params, targetID); p != nil && p.FrameID != "" && len(trees) < 8 {
			nextTree++
			trees[nextTree] = p
			_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := ws.WriteJSON(map[string]any{"id": nextTree, "method": "Page.getFrameTree", "params": map[string]any{}}); err != nil {
				return
			}
		}
	}
}

// watchChooserTracked follows a tracking session's active page (citadel-cli#1738
// S3): it attaches the watcher to the active target and redials when the
// active target switches or closes. A target change clears the pending
// chooser: the page it was recorded on is no longer the one acted on.
func (s *cobrowseSession) watchChooserTracked(port int, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		if !s.browserAlive(port) {
			return
		}
		s.mu.Lock()
		want := ""
		if s.proc != nil {
			want = s.proc.browserID
		}
		s.mu.Unlock()
		// No attach until the browser's id is known: the id is recorded at
		// launch, and without it nothing proves this port answers for this
		// session. Until then (or while verification fails) retry after the
		// reconnect delay, as the untracked watcher does.
		if want == "" || verifyCDPBrowserID(port, want) != nil {
			select {
			case <-stop:
				return
			case <-time.After(chooserDelay()):
			}
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		actx, acancel := context.WithTimeout(ctx, targetSyncTimeout)
		tg, err := targetSetFor(port).activeTarget(actx, port)
		acancel()
		if err != nil {
			// No usable active page (none yet, or the last page is refused):
			// try again after the reconnect delay.
			cancel()
			select {
			case <-stop:
				return
			case <-time.After(chooserDelay()):
			}
			continue
		}
		changed := s.watchTrackedOnce(ctx, port, tg)
		cancel()
		if changed {
			// The active target switched or closed: redial it at once.
			continue
		}
		select {
		case <-stop:
			return
		case <-time.After(chooserDelay()):
		}
	}
}

// watchTrackedOnce dials the target tg and reads its events until the
// connection drops, the session stops, or the active target switches or
// closes. It reports whether the active target changed, which clears the
// pending chooser and calls for a redial.
func (s *cobrowseSession) watchTrackedOnce(ctx context.Context, port int, tg cdpTarget) bool {
	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	ws, _, err := cdppipe.Dialer().DialContext(dctx, tg.WebSocketDebuggerURL, nil)
	dcancel()
	if err != nil {
		return false
	}
	defer ws.Close()
	if err := chooserSetup(ws); err != nil {
		return false
	}
	s.mu.Lock()
	s.watchTarget = tg.ID
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.readChooserEvents(ws, tg.ID); close(done) }()
	// stopReader closes the connection and waits for the reader goroutine to
	// finish, so no event from this page can be recorded after the caller
	// clears. It also stops keying events to this target.
	stopReader := func() {
		_ = ws.Close()
		<-done
		s.mu.Lock()
		s.watchTarget = ""
		s.mu.Unlock()
	}
	ticker := time.NewTicker(chooserDelay())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			stopReader()
			// The stop already cleared the chooser; clearing again after the
			// reader has stopped makes sure no late event survives it.
			s.clearChooser()
			return false
		case <-done:
			s.mu.Lock()
			s.watchTarget = ""
			s.mu.Unlock()
			// The reader has finished, so no late event can be recorded after
			// this clear: a page that closed, even with no replacement page to
			// redial, must not leave its chooser pending.
			s.clearChooser()
			return false
		case <-ticker.C:
			sctx, cancel := context.WithTimeout(ctx, targetSyncTimeout)
			snap, err := targetSetFor(port).sync(sctx, port)
			cancel()
			if err != nil {
				continue
			}
			if snap.Active != tg.ID {
				// The page the chooser was recorded on stopped being the
				// active one (switched or closed): stop reading it, then
				// clear and redial.
				stopReader()
				s.clearChooser()
				return true
			}
		}
	}
}
