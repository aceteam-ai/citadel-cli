// Owner attach for local-mode co-browse sessions (citadel-cli#1739, slice S4 of
// docs/local-cobrowse-upload-and-edit.md).
//
// In local mode the person at the keyboard owns the browser. They answer a
// pending file chooser from the local viewer (an HTTP action behind the
// viewer's guard and bearer), and an agent's file attach is dispatched only
// after the human approves it (ApproveCommit). Both reach the browser through
// OwnerAttachStagedFile and nothing else: the stream's file_attach input stays
// off for a page-tracking manager (HumanFileAttachSupported).
//
// It shares fillFileInput with set_file_input and the node's human attach. Only
// the fences differ (the design's Q3 table, local column):
//
//   - the session belongs to a local-mode, page-tracking manager;
//   - the page is the chooser's own target, still the active one;
//   - the chooser is the same one (pointer, generation id, backend node id,
//     target id), not cross-site, and still watched;
//   - the frame URL and loaderId are the ones captured when it opened, and
//     every ancestor frame shares the top page's origin;
//   - the driver (agent or human) is unchanged since the attach began;
//   - uploads are on (SetFilesAllowed, wired to the local uploads gate);
//   - the staged file still has the hash it had when the attach began (and
//     the approved hash, for an agent attach);
//   - the browser is the same live process, and the request context is not
//     done.
//
// Every awaited CDP read is followed by a check of all of them
// (ownerFencedCaller), and the last check sits immediately before
// DOM.setFileInputFiles with no await after it.
package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

// Owner attach refusals beyond the shared ones. Fixed reasons; none carries a
// path, URL or content.
var (
	// ErrChooserCrossSite refuses a chooser opened in a frame whose origin
	// differs from the top page's (design decision 8).
	ErrChooserCrossSite = errors.New("the file chooser is in a frame from another site")
	// ErrDriverChanged refuses an attach whose driver (agent or human)
	// changed after it began.
	ErrDriverChanged = errors.New("control of the session changed during the attach")
	// ErrStagedFileChanged refuses an attach whose staged file changed.
	ErrStagedFileChanged = errors.New("the staged file changed")
)

// OwnerAttach names the pending chooser an owner attach answers. Every field
// must match the chooser that is pending at dispatch.
type OwnerAttach struct {
	// ChooserID is the chooser's generation id from the session status.
	ChooserID uint64
	// BackendNodeID is the chooser's input.
	BackendNodeID int
	// TargetID is the page the chooser was opened on.
	TargetID string
	// StagedSHA256, when set, is the hash a human approved (an agent attach):
	// the staged file must still have exactly these bytes.
	StagedSHA256 string
	// Actor labels the audit line: "user" for the human's press, "agent" for
	// an approved agent attach.
	Actor string
}

func (a OwnerAttach) valid() bool {
	if a.ChooserID == 0 || a.BackendNodeID <= 0 || a.TargetID == "" {
		return false
	}
	if a.Actor != "user" && a.Actor != "agent" {
		return false
	}
	if a.StagedSHA256 != "" {
		raw, err := hex.DecodeString(a.StagedSHA256)
		if err != nil || len(raw) != sha256.Size {
			return false
		}
	}
	return a.Actor != "agent" || a.StagedSHA256 != ""
}

// ownerAttachBinding is everything captured when an owner attach begins.
type ownerAttachBinding struct {
	ctx       context.Context
	chooser   *FileChooserPending
	bound     FileChooserPending
	port      int
	browserID string
	handoff   bool
	req       OwnerAttach
	name      string
	path      string
	sha256    string
}

// ownerAttachFence checks every binding that does not need the browser. It
// awaits nothing, so it can sit immediately before the dispatch.
func (m *CobrowseSessionManager) ownerAttachFence(s *cobrowseSession, b *ownerAttachBinding) error {
	if b.ctx.Err() != nil {
		return ErrViewerGone
	}
	if !m.filesPermitted() {
		return ErrAttachFilesDisabled
	}
	s.mu.Lock()
	proc := s.proc
	chooser := s.chooser
	watching := s.watchTarget == b.req.TargetID && !s.watchStopped
	handoff := s.explicitHandoff
	s.mu.Unlock()
	if proc == nil || proc.debugPort != b.port || proc.browserID != b.browserID {
		return ErrNotStarted
	}
	select {
	case <-proc.exited:
		return ErrNotStarted
	default:
	}
	if handoff != b.handoff {
		return ErrDriverChanged
	}
	if chooser == nil || chooser != b.chooser || !watching {
		return ErrTargetChanged
	}
	cur := *chooser
	if cur.ChooserID != b.req.ChooserID || cur.BackendNodeID != b.req.BackendNodeID || cur.TargetID != b.req.TargetID ||
		cur.FrameID != b.bound.FrameID || cur.FrameURL != b.bound.FrameURL || cur.LoaderID != b.bound.LoaderID {
		return ErrTargetChanged
	}
	if cur.CrossSite {
		return ErrChooserCrossSite
	}
	path, file, err := s.resolveStagedFile(b.name)
	if err != nil || path != b.path || file.SHA256 != b.sha256 {
		return ErrStagedFileChanged
	}
	return nil
}

// ownerFencedCaller runs the owner fence after every awaited CDP read, so a
// binding that changes during any round trip refuses before the next call.
// The dispatch itself is not followed by a fence: once it is sent, a fence
// failure would misreport an attach that happened.
type ownerFencedCaller struct {
	c     cdpCaller
	fence func() error
}

func (f ownerFencedCaller) Call(method string, params map[string]any) (map[string]any, error) {
	res, err := f.c.Call(method, params)
	if method == "DOM.setFileInputFiles" {
		return res, err
	}
	if ferr := f.fence(); ferr != nil {
		return nil, ferr
	}
	return res, err
}

// OwnerAttachStagedFile fills the pending file chooser's input with one staged
// file, for local mode's owner: the human's press in the local viewer, or an
// agent attach the human approved. ctx is the requesting HTTP request's (or
// the approval's); once it is done nothing is dispatched. On any refusal
// nothing reaches the browser, and a page_changed refusal clears the chooser
// if it is still the one captured. The audit line carries actor, name, size
// and sha256, never bytes or a path.
func (m *CobrowseSessionManager) OwnerAttachStagedFile(ctx context.Context, id string, req OwnerAttach, stagedName string) (StagedFile, error) {
	if ctx.Err() != nil {
		return StagedFile{}, ErrViewerGone
	}
	if !req.valid() {
		return StagedFile{}, ErrChooserMismatch
	}
	if !m.filesPermitted() {
		return StagedFile{}, ErrAttachFilesDisabled
	}
	if !m.LocalMode() || !m.TargetsEnabled() {
		return StagedFile{}, errAttachNotApplicable
	}
	s, err := m.sessionForEffectAction(id)
	if err != nil {
		return StagedFile{}, err
	}
	s.mu.Lock()
	tracking, guarded := s.tracking, s.effectWanted
	s.mu.Unlock()
	if !tracking {
		return StagedFile{}, errAttachNotApplicable
	}
	if guarded {
		return StagedFile{}, ErrEffectGuardUnavailable
	}
	// One attach at a time, and never beside an approved node fill.
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	s.actionMu.Lock()
	defer s.actionMu.Unlock()

	b := &ownerAttachBinding{ctx: ctx, req: req, name: stagedName}
	s.mu.Lock()
	running := s.proc != nil
	if running {
		b.port, b.browserID = s.proc.debugPort, s.proc.browserID
	}
	b.handoff = s.explicitHandoff
	b.chooser = s.chooser
	if b.chooser != nil {
		b.bound = *b.chooser
	}
	watching := s.watchTarget == req.TargetID && !s.watchStopped
	s.mu.Unlock()
	if !running || b.port == 0 || b.browserID == "" {
		return StagedFile{}, ErrNotStarted
	}
	// Binding: only the chooser the page opened, never an arbitrary node.
	if b.chooser == nil {
		return StagedFile{}, ErrNoPendingChooser
	}
	if b.bound.ChooserID != req.ChooserID || b.bound.BackendNodeID != req.BackendNodeID || b.bound.TargetID != req.TargetID {
		return StagedFile{}, ErrChooserMismatch
	}
	if b.bound.CrossSite {
		return StagedFile{}, ErrChooserCrossSite
	}
	if !watching || b.bound.FrameID == "" || b.bound.FrameURL == "" || b.bound.LoaderID == "" ||
		verifiedChooserOrigin(b.bound.FrameURL) == "" {
		return StagedFile{}, errAttachChooserMissing
	}
	// Resolve and hash before any CDP call, so a refused path never reaches
	// the browser.
	path, file, err := s.resolveStagedFile(stagedName)
	if err != nil {
		return StagedFile{}, err
	}
	if req.StagedSHA256 != "" && file.SHA256 != req.StagedSHA256 {
		return StagedFile{}, ErrStagedFileChanged
	}
	b.path, b.sha256 = path, file.SHA256

	budget, cancel := newActionBudget()
	defer cancel()
	fence := func() error { return m.ownerAttachFence(s, b) }
	// The page must be the chooser's own target and the active one. The pin
	// is the active page's own socket, so every call below goes to it.
	p, err := pinForCtx(budget.act, b.port)
	if err != nil {
		return StagedFile{}, err
	}
	if p.id != req.TargetID {
		s.clearChooserIf(b.chooser)
		return StagedFile{}, ErrTargetChanged
	}
	p.session = s
	if err := fence(); err != nil {
		return StagedFile{}, m.ownerAttachRefused(s, b, err)
	}
	conn, err := openCDPConn(budget.act, p)
	if err != nil {
		return StagedFile{}, err
	}
	defer conn.Close()
	c := ownerFencedCaller{c: conn, fence: fence}
	var eff ActionEffects
	err = s.fillFileInput(c, &eff, fileFill{
		backendNodeID: req.BackendNodeID,
		chooserFrame:  b.bound.FrameID,
		expectedURL:   b.bound.FrameURL,
		path:          path,
		file:          file,
		fence:         fence,
		// After the last frame URL read: the active page (awaits), the frame
		// tree with loaderId and ancestor origins (awaits, and the fenced
		// caller re-checks after it), then every binding with no await after
		// it.
		driverFence: func() error {
			if err := pageActiveErr(budget.act, p); err != nil {
				return err
			}
			if err := checkChooserTree(c, b.bound); err != nil {
				return err
			}
			return fence()
		},
	})
	if err != nil {
		if eff.Dispatched {
			return StagedFile{}, err
		}
		// A step may report a fence failure under its own error (a failed
		// node lookup reads as page_changed): name the binding that broke.
		if ferr := fence(); ferr != nil {
			err = ferr
		}
		return StagedFile{}, m.ownerAttachRefused(s, b, err)
	}
	log.Printf("[cobrowse] audit file_attach actor=%s session=%s name=%q size=%d sha256=%s", req.Actor, id, file.Name, file.Size, file.SHA256)
	return file, nil
}

// ownerAttachRefused clears a chooser that is no longer where it opened (only
// if it is still the captured one) and returns the refusal unchanged.
func (m *CobrowseSessionManager) ownerAttachRefused(s *cobrowseSession, b *ownerAttachBinding, err error) error {
	if errors.Is(err, ErrTargetChanged) || errors.Is(err, ErrChooserCrossSite) {
		s.clearChooserIf(b.chooser)
	}
	return err
}

// RevalidateChooser re-resolves the pending chooser's input in an isolated
// world of its frame (DOM.resolveNode plus checkFileInput) and clears the
// chooser when its page is no longer the active one, its frame moved, or its
// node is gone or is no longer an enabled file input. It reports whether a
// chooser is still pending afterwards. A failure to reach the browser at all
// is returned as an error and leaves the chooser as it was. It never fills
// anything and runs no page script.
func (m *CobrowseSessionManager) RevalidateChooser(ctx context.Context, id string) (bool, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	chooser := s.chooser
	var bound FileChooserPending
	if chooser != nil {
		bound = *chooser
	}
	port := 0
	if s.proc != nil {
		port = s.proc.debugPort
	}
	tracking := s.tracking
	s.mu.Unlock()
	if chooser == nil {
		return false, nil
	}
	if port == 0 || !s.browserAlive(port) {
		return true, ErrNotStarted
	}
	cctx, cancel := context.WithTimeout(ctx, CobrowseActionDeadline)
	defer cancel()
	var p pin
	if tracking {
		p, err = pinForCtx(cctx, port)
		if err != nil {
			return true, err
		}
		if p.id != bound.TargetID {
			s.clearChooserIf(chooser)
			return false, nil
		}
	} else {
		p = pin{port: port}
	}
	p.session = s
	conn, err := openCDPConn(cctx, p)
	if err != nil {
		return true, err
	}
	defer conn.Close()
	if !chooserNodeLive(conn, bound) {
		s.clearChooserIf(chooser)
		return false, nil
	}
	s.mu.Lock()
	still := s.chooser == chooser
	s.mu.Unlock()
	return still, nil
}

// chooserNodeLive reports whether the chooser's frame is still where it
// opened and its node still resolves, in an isolated world of that frame, to
// an enabled file input. Any failure counts as gone (fail closed).
func chooserNodeLive(c cdpCaller, bound FileChooserPending) bool {
	if bound.FrameID == "" || bound.BackendNodeID <= 0 {
		return false
	}
	tree, err := c.Call("Page.getFrameTree", nil)
	if err != nil {
		return false
	}
	info, _, _ := frameInfoFromTree(tree, bound.FrameID)
	if !info.found || (bound.FrameURL != "" && info.url != bound.FrameURL) ||
		(bound.LoaderID != "" && info.loaderID != bound.LoaderID) {
		return false
	}
	w, err := c.Call("Page.createIsolatedWorld", map[string]any{"frameId": bound.FrameID, "worldName": "citadel-upload"})
	if err != nil {
		return false
	}
	ctxID, ok := w["executionContextId"].(float64)
	if !ok || ctxID == 0 {
		return false
	}
	res, err := c.Call("DOM.resolveNode", map[string]any{"backendNodeId": bound.BackendNodeID, "executionContextId": int(ctxID)})
	if err != nil {
		return false
	}
	obj, _ := res["object"].(map[string]any)
	objectID, _ := obj["objectId"].(string)
	if objectID == "" {
		return false
	}
	return checkFileInput(c, objectID) == nil
}

// RemoveStagedFile deletes one staged file from the session's staging dir. The
// name goes through the same validation as resolveStagedFile: a valid base
// name, a regular file directly inside this session's own staging dir, with no
// symlink on the way. It never touches the browser, so it works while uploads
// are off and while anyone drives. The audit line carries name, size and
// sha256 only.
func (m *CobrowseSessionManager) RemoveStagedFile(id, name string) (StagedFile, error) {
	if err := ValidateStagedName(name); err != nil {
		return StagedFile{}, err
	}
	s, err := m.sessionForAction(id)
	if err != nil {
		return StagedFile{}, err
	}
	s.stageMu.Lock()
	defer s.stageMu.Unlock()
	if s.stageClosed {
		return StagedFile{}, ErrNotStarted
	}
	path, file, err := s.resolveStagedFile(name)
	if err != nil {
		return StagedFile{}, err
	}
	// Remove the entry by its checked name inside the checked dir. A swap of
	// the leaf after the check can only remove an entry of this dir.
	if filepath.Base(path) != name {
		return StagedFile{}, fmt.Errorf("%w: unexpected staged path", ErrStagedPathRefused)
	}
	if err := os.Remove(path); err != nil {
		return StagedFile{}, stagingFailure("remove staged file", err)
	}
	log.Printf("[cobrowse] audit remove_file session=%s name=%q size=%d sha256=%s", id, file.Name, file.Size, file.SHA256)
	return file, nil
}
