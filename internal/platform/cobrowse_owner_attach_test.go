package platform

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// ownerAttachEnv is a local-mode, page-tracking session on the fake CDP server
// with one pending chooser on the active page "1" and one staged file.
type ownerAttachEnv struct {
	m       *CobrowseSessionManager
	s       *cobrowseSession
	f       *fakeCDPServer
	ff      *fileInputFake
	id      string
	req     OwnerAttach
	allowed atomic.Bool
	ctx     context.Context
	cancel  context.CancelFunc

	hookMu sync.Mutex
	// hook runs after the fake answers its n-th CDP call (1-based).
	hook    func(n int, method string)
	methods []string
}

func newOwnerAttachEnv(t *testing.T) *ownerAttachEnv {
	t.Helper()
	f := startFakeCDPServer(t)
	f.listedURL = func() string { return portalURL }
	installFixedPortLauncher(t, f.port)
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	m.EnableLocalMode()
	m.EnableTargetTracking(nil, nil)
	e := &ownerAttachEnv{m: m, f: f}
	e.allowed.Store(true)
	m.SetFilesAllowed(e.allowed.Load)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	e.id = st.ID
	t.Cleanup(func() { _ = m.StopAll() })
	e.s, err = m.sessionForAction(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The fake page has no event stream: install what the tracked watcher
	// records for a verified chooser on the active page.
	e.s.stopChooserWatch()
	e.s.mu.Lock()
	e.s.watchStopped = false
	e.s.watchTarget = "1"
	if e.s.proc.browserID == "" {
		e.s.proc.browserID = "fake-browser"
	}
	e.s.chooser = &FileChooserPending{BackendNodeID: 7, ChooserID: 3, TargetID: "1",
		FrameID: "R", FrameURL: portalURL, LoaderID: "load-1"}
	e.s.mu.Unlock()
	e.ff = &fileInputFake{frames: []fakeFrame{{ID: "R", URL: "https://portal.example/file?x=1", Fragment: "#step2", LoaderID: "load-1"}}}
	e.ff.install(f)
	f.mu.Lock()
	inner := f.custom
	f.custom = func(method string, params map[string]any) (map[string]any, bool) {
		res, ok := inner(method, params)
		e.hookMu.Lock()
		e.methods = append(e.methods, method)
		n, hook := len(e.methods), e.hook
		e.hookMu.Unlock()
		if hook != nil {
			hook(n, method)
		}
		return res, ok
	}
	f.mu.Unlock()
	data := []byte("staged document")
	if _, err := m.StageFile(st.ID, "a.pdf", data); err != nil {
		t.Fatal(err)
	}
	e.req = OwnerAttach{ChooserID: 3, BackendNodeID: 7, TargetID: "1", Actor: "user"}
	e.ctx, e.cancel = context.WithCancel(context.Background())
	t.Cleanup(e.cancel)
	return e
}

func (e *ownerAttachEnv) dispatches() int { return len(e.f.callsFor("DOM.setFileInputFiles")) }

func (e *ownerAttachEnv) chooser() *FileChooserPending {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	return e.s.chooser
}

func (e *ownerAttachEnv) attach() (StagedFile, error) {
	return e.m.OwnerAttachStagedFile(e.ctx, e.id, e.req, "a.pdf")
}

func TestOwnerAttachDeliversAndClearsChooser(t *testing.T) {
	e := newOwnerAttachEnv(t)
	got, err := e.attach()
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "a.pdf" || got.Size != int64(len("staged document")) || len(got.SHA256) != 64 {
		t.Fatalf("staged = %+v", got)
	}
	calls := e.f.callsFor("DOM.setFileInputFiles")
	if len(calls) != 1 || calls[0].Params["objectId"] != "obj1" {
		t.Fatalf("dispatch = %+v", calls)
	}
	files, _ := calls[0].Params["files"].([]any)
	if len(files) != 1 || !strings.HasSuffix(files[0].(string), filepath.Join(cobrowseStagingDirName, "a.pdf")) {
		t.Fatalf("files = %v", files)
	}
	if w := e.f.callsFor("Page.createIsolatedWorld"); len(w) == 0 || w[0].Params["frameId"] != "R" {
		t.Fatalf("not resolved in the chooser frame's isolated world: %+v", w)
	}
	noPageWorldFenceReads(t, e.f)
	if e.chooser() != nil {
		t.Fatal("the chooser should clear once its input is filled")
	}
}

func TestOwnerAttachApprovedAgentHashBinds(t *testing.T) {
	e := newOwnerAttachEnv(t)
	sum := sha256.Sum256([]byte("staged document"))
	e.req.Actor, e.req.StagedSHA256 = "agent", hex.EncodeToString(sum[:])
	if _, err := e.attach(); err != nil {
		t.Fatal(err)
	}
	e = newOwnerAttachEnv(t)
	other := sha256.Sum256([]byte("something else"))
	e.req.Actor, e.req.StagedSHA256 = "agent", hex.EncodeToString(other[:])
	if _, err := e.attach(); !errors.Is(err, ErrStagedFileChanged) {
		t.Fatalf("err = %v", err)
	}
	// An agent attach without an approved hash is not a valid request.
	e.req.StagedSHA256 = ""
	if _, err := e.attach(); !errors.Is(err, ErrChooserMismatch) {
		t.Fatalf("err = %v", err)
	}
	if e.dispatches() != 0 {
		t.Fatal("a refused agent attach reached the browser")
	}
}

// Refusals decided before any CDP call: nothing is dispatched, and most never
// reach the browser at all.
func TestOwnerAttachRefusesUpFront(t *testing.T) {
	tests := map[string]struct {
		change func(*testing.T, *ownerAttachEnv)
		want   error
	}{
		"wrong chooser id": {func(_ *testing.T, e *ownerAttachEnv) { e.req.ChooserID++ }, ErrChooserMismatch},
		"older chooser id": {func(_ *testing.T, e *ownerAttachEnv) { e.req.ChooserID-- }, ErrChooserMismatch},
		"wrong node":       {func(_ *testing.T, e *ownerAttachEnv) { e.req.BackendNodeID++ }, ErrChooserMismatch},
		"wrong target":     {func(_ *testing.T, e *ownerAttachEnv) { e.req.TargetID = "2" }, ErrChooserMismatch},
		"no actor":         {func(_ *testing.T, e *ownerAttachEnv) { e.req.Actor = "" }, ErrChooserMismatch},
		"uploads off":      {func(_ *testing.T, e *ownerAttachEnv) { e.allowed.Store(false) }, ErrAttachFilesDisabled},
		"request gone":     {func(_ *testing.T, e *ownerAttachEnv) { e.cancel() }, ErrViewerGone},
		"no staged file":   {func(t *testing.T, e *ownerAttachEnv) { mustRemove(t, e, "a.pdf") }, ErrStagedPathRefused},
		"cross-site chooser": {func(_ *testing.T, e *ownerAttachEnv) {
			e.setChooser(func(p *FileChooserPending) { p.CrossSite = true })
		}, ErrChooserCrossSite},
		"frame URL unknown": {func(_ *testing.T, e *ownerAttachEnv) { e.setChooser(func(p *FileChooserPending) { p.FrameURL = "" }) }, errAttachChooserMissing},
		"loader unknown":    {func(_ *testing.T, e *ownerAttachEnv) { e.setChooser(func(p *FileChooserPending) { p.LoaderID = "" }) }, errAttachChooserMissing},
		"not an http origin": {func(_ *testing.T, e *ownerAttachEnv) {
			e.setChooser(func(p *FileChooserPending) { p.FrameURL = "file:///x" })
		}, errAttachChooserMissing},
		"no pending chooser": {func(_ *testing.T, e *ownerAttachEnv) { e.s.clearChooser() }, ErrNoPendingChooser},
		"watcher on another": {func(_ *testing.T, e *ownerAttachEnv) { e.setSession(func(s *cobrowseSession) { s.watchTarget = "2" }) }, errAttachChooserMissing},
		"watcher stopped": {func(_ *testing.T, e *ownerAttachEnv) {
			e.setSession(func(s *cobrowseSession) { s.watchStopped = true })
		}, errAttachChooserMissing},
		// The chooser and the watcher are on page "2", but "1" is the active
		// page: the chooser's own target is no longer the one acted on.
		"chooser page not active": {func(_ *testing.T, e *ownerAttachEnv) {
			e.setSession(func(s *cobrowseSession) { s.watchTarget = "2"; s.chooser.TargetID = "2" })
			e.req.TargetID = "2"
		}, ErrTargetChanged},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			e := newOwnerAttachEnv(t)
			tc.change(t, e)
			_, err := e.attach()
			if err == nil {
				t.Fatal("refused attach was accepted")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if e.dispatches() != 0 {
				t.Fatal("a refused attach reached the browser")
			}
		})
	}
}

func (e *ownerAttachEnv) setChooser(f func(*FileChooserPending)) {
	e.s.mu.Lock()
	f(e.s.chooser)
	e.s.mu.Unlock()
}

func (e *ownerAttachEnv) setSession(f func(*cobrowseSession)) {
	e.s.mu.Lock()
	f(e.s)
	e.s.mu.Unlock()
}

func mustRemove(t *testing.T, e *ownerAttachEnv, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(e.s.stagingDirPath(), name)); err != nil {
		t.Fatal(err)
	}
}

// Each binding is broken in turn right after each awaited CDP read of an
// otherwise successful attach, and nothing is ever dispatched.
func TestOwnerAttachEachFenceAfterEachAwaitedRead(t *testing.T) {
	// The CDP reads of a successful attach, in order.
	probe := newOwnerAttachEnv(t)
	if _, err := probe.attach(); err != nil {
		t.Fatal(err)
	}
	probe.hookMu.Lock()
	var reads []string
	for _, m := range probe.methods {
		if m == "DOM.setFileInputFiles" {
			break
		}
		reads = append(reads, m)
	}
	probe.hookMu.Unlock()
	if len(reads) < 5 {
		t.Fatalf("too few awaited reads before the dispatch: %v", reads)
	}
	breaks := map[string]struct {
		change func(*testing.T, *ownerAttachEnv)
		want   error
	}{
		"uploads off":  {func(_ *testing.T, e *ownerAttachEnv) { e.allowed.Store(false) }, ErrAttachFilesDisabled},
		"request gone": {func(_ *testing.T, e *ownerAttachEnv) { e.cancel() }, ErrViewerGone},
		"driver changed": {func(_ *testing.T, e *ownerAttachEnv) {
			e.setSession(func(s *cobrowseSession) { s.explicitHandoff = true })
		}, ErrDriverChanged},
		"chooser replaced": {func(_ *testing.T, e *ownerAttachEnv) {
			e.setSession(func(s *cobrowseSession) {
				next := *s.chooser
				next.ChooserID++
				s.chooser = &next
			})
		}, ErrTargetChanged},
		"chooser cleared": {func(_ *testing.T, e *ownerAttachEnv) { e.s.clearChooser() }, ErrTargetChanged},
		"chooser went cross-site": {func(_ *testing.T, e *ownerAttachEnv) {
			e.setChooser(func(p *FileChooserPending) { p.CrossSite = true })
		}, ErrChooserCrossSite},
		"watcher moved": {func(_ *testing.T, e *ownerAttachEnv) {
			e.setSession(func(s *cobrowseSession) { s.watchTarget = "2" })
		}, ErrTargetChanged},
		"staged bytes changed": {func(t *testing.T, e *ownerAttachEnv) {
			if err := os.WriteFile(filepath.Join(e.s.stagingDirPath(), "a.pdf"), []byte("changed"), 0o600); err != nil {
				t.Error(err)
			}
		}, ErrStagedFileChanged},
		"staged file removed": {func(t *testing.T, e *ownerAttachEnv) { mustRemove(t, e, "a.pdf") }, ErrStagedFileChanged},
	}
	for i := range reads {
		for name, br := range breaks {
			t.Run(reads[i]+"#"+itoa(i+1)+"/"+name, func(t *testing.T) {
				e := newOwnerAttachEnv(t)
				at := i + 1
				var once sync.Once
				e.hookMu.Lock()
				e.hook = func(n int, _ string) {
					if n == at {
						once.Do(func() { br.change(t, e) })
					}
				}
				e.hookMu.Unlock()
				_, err := e.attach()
				if !errors.Is(err, br.want) {
					t.Fatalf("err = %v, want %v", err, br.want)
				}
				if e.dispatches() != 0 {
					t.Fatal("a broken binding still dispatched")
				}
			})
		}
	}
}

// A same-URL reload changes the loaderId: an attach whose frame reloads during
// any of its frame tree reads is refused, nothing is dispatched, and the stale
// chooser is cleared.
func TestOwnerAttachRefusesReloadAtEachFrameRead(t *testing.T) {
	probe := newOwnerAttachEnv(t)
	if _, err := probe.attach(); err != nil {
		t.Fatal(err)
	}
	probe.ff.mu.Lock()
	trees := probe.ff.trees
	probe.ff.mu.Unlock()
	if trees < 2 {
		t.Fatalf("frame tree reads = %d", trees)
	}
	for k := 1; k <= trees; k++ {
		t.Run("read "+itoa(k), func(t *testing.T) {
			e := newOwnerAttachEnv(t)
			e.ff.mu.Lock()
			e.ff.onFrameTree = func(n int) {
				if n == k {
					e.ff.mu.Lock()
					e.ff.frames[0].LoaderID = "load-2"
					e.ff.mu.Unlock()
				}
			}
			e.ff.mu.Unlock()
			if _, err := e.attach(); !errors.Is(err, ErrTargetChanged) {
				t.Fatalf("err = %v", err)
			}
			if e.dispatches() != 0 {
				t.Fatal("a reloaded frame still received the file")
			}
			if e.chooser() != nil {
				t.Fatal("a stale chooser was kept")
			}
		})
	}
}

// A cross-origin ancestor at dispatch is refused even when the chooser frame
// itself was recorded as same-site.
func TestOwnerAttachRefusesCrossOriginAncestorAtDispatch(t *testing.T) {
	e := newOwnerAttachEnv(t)
	e.setChooser(func(p *FileChooserPending) { p.FrameID = "F" })
	e.ff.mu.Lock()
	e.ff.frames = []fakeFrame{{ID: "R", URL: "https://other.example/"}, {ID: "F", URL: "https://portal.example/file?x=1", Fragment: "#step2", LoaderID: "load-1"}}
	e.ff.mu.Unlock()
	if _, err := e.attach(); !errors.Is(err, ErrTargetChanged) {
		t.Fatalf("err = %v", err)
	}
	if e.dispatches() != 0 {
		t.Fatal("a cross-origin ancestor received the file")
	}
}

// Only a local-mode, page-tracking manager has the owner attach. The node-wide
// manager (which tracks pages too) and a plain manager refuse it.
func TestOwnerAttachOnlyForLocalMode(t *testing.T) {
	f := startFakeCDPServer(t)
	installFixedPortLauncher(t, f.port)
	node := newCobrowseSessionManager(trustedBaseDir(t), 8)
	node.EnableTargetTracking(nil, nil)
	node.SetFilesAllowed(func() bool { return true })
	nst, err := node.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = node.StopAll() })
	req := OwnerAttach{ChooserID: 1, BackendNodeID: 7, TargetID: "1", Actor: "user"}
	if _, err := node.OwnerAttachStagedFile(context.Background(), nst.ID, req, "a.pdf"); !errors.Is(err, errAttachNotApplicable) {
		t.Fatalf("node-wide tracking manager: %v", err)
	}
	if n := len(f.callsFor("DOM.setFileInputFiles")); n != 0 {
		t.Fatalf("%d dispatches", n)
	}
	m, st := startFakeSession(t)
	m.SetFilesAllowed(func() bool { return true })
	if _, err := m.OwnerAttachStagedFile(context.Background(), st.ID, req, "a.pdf"); !errors.Is(err, errAttachNotApplicable) {
		t.Fatalf("plain manager: %v", err)
	}
}

// A page-tracking manager is never offered the stream's file_attach input, and
// the node's human attach refuses its sessions: local mode attaches only
// through OwnerAttachStagedFile, which the local runtime wires to the uploads
// gate (SetFilesAllowed).
func TestTrackedManagerAttachesOnlyThroughOwnerAttach(t *testing.T) {
	e := newOwnerAttachEnv(t)
	if e.m.HumanFileAttachSupported() {
		t.Fatal("a tracking manager must not offer the stream file_attach input")
	}
	e.setSession(func(s *cobrowseSession) { s.explicitHandoff = true; s.state = SessionAttached })
	if _, err := e.m.HumanAttachStagedFile(context.Background(), e.id, 7, "a.pdf"); !errors.Is(err, errAttachNotApplicable) {
		t.Fatalf("stream attach on a tracking session: %v", err)
	}
	if _, ok := e.m.HumanFileAttachOffer(e.id); ok {
		t.Fatal("a tracking session offered the stream attach")
	}
	if e.dispatches() != 0 {
		t.Fatal("the stream path dispatched")
	}
	// Uploads off (the wired gate) refuses the owner attach too.
	e.allowed.Store(false)
	if _, err := e.attach(); !errors.Is(err, ErrAttachFilesDisabled) {
		t.Fatalf("uploads off: %v", err)
	}
	e.allowed.Store(true)
	// The human may attach while they drive: the owner attach does not need
	// the agent to be driving, only the driver to stay the same.
	if _, err := e.attach(); err != nil {
		t.Fatalf("owner attach while the human drives: %v", err)
	}
	if e.dispatches() != 1 {
		t.Fatalf("dispatches = %d", e.dispatches())
	}
}

func TestRevalidateChooser(t *testing.T) {
	// A live file input keeps the chooser.
	e := newOwnerAttachEnv(t)
	still, err := e.m.RevalidateChooser(context.Background(), e.id)
	if err != nil || !still || e.chooser() == nil {
		t.Fatalf("live chooser: still=%v err=%v", still, err)
	}
	if e.dispatches() != 0 {
		t.Fatal("revalidation dispatched")
	}
	for _, r := range e.f.callsFor("DOM.resolveNode") {
		if r.Params["executionContextId"] != float64(42) {
			t.Fatalf("node resolved outside the isolated world: %+v", r.Params)
		}
	}
	// No chooser: nothing to do.
	e.s.clearChooser()
	if still, err := e.m.RevalidateChooser(context.Background(), e.id); err != nil || still {
		t.Fatalf("no chooser: still=%v err=%v", still, err)
	}

	gone := map[string]func(*ownerAttachEnv){
		"node removed": func(e *ownerAttachEnv) {
			e.f.mu.Lock()
			inner := e.f.custom
			e.f.custom = func(method string, params map[string]any) (map[string]any, bool) {
				if method == "DOM.resolveNode" {
					return map[string]any{}, true
				}
				return inner(method, params)
			}
			e.f.mu.Unlock()
		},
		"not a file input": func(e *ownerAttachEnv) {
			e.f.mu.Lock()
			inner := e.f.custom
			e.f.custom = func(method string, params map[string]any) (map[string]any, bool) {
				if method == "Runtime.callFunctionOn" {
					return map[string]any{"result": map[string]any{"value": map[string]any{"file": false}}}, true
				}
				return inner(method, params)
			}
			e.f.mu.Unlock()
		},
		"detached file input": func(e *ownerAttachEnv) {
			e.f.mu.Lock()
			inner := e.f.custom
			e.f.custom = func(method string, params map[string]any) (map[string]any, bool) {
				if method == "Runtime.callFunctionOn" {
					return map[string]any{"result": map[string]any{"value": map[string]any{"file": true, "connected": false}}}, true
				}
				return inner(method, params)
			}
			e.f.mu.Unlock()
		},
		"frame reloaded": func(e *ownerAttachEnv) {
			e.ff.mu.Lock()
			e.ff.frames[0].LoaderID = "load-2"
			e.ff.mu.Unlock()
		},
		"page not active": func(e *ownerAttachEnv) { e.setChooser(func(p *FileChooserPending) { p.TargetID = "2" }) },
	}
	for name, change := range gone {
		t.Run(name, func(t *testing.T) {
			e := newOwnerAttachEnv(t)
			change(e)
			still, err := e.m.RevalidateChooser(context.Background(), e.id)
			if err != nil || still || e.chooser() != nil {
				t.Fatalf("still=%v err=%v chooser=%+v", still, err, e.chooser())
			}
		})
	}
}

func TestRemoveStagedFile(t *testing.T) {
	e := newOwnerAttachEnv(t)
	got, err := e.m.RemoveStagedFile(e.id, "a.pdf")
	if err != nil || got.Name != "a.pdf" || got.Size != int64(len("staged document")) {
		t.Fatalf("remove = %+v %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(e.s.stagingDirPath(), "a.pdf")); !os.IsNotExist(err) {
		t.Fatalf("file survived: %v", err)
	}
	if _, err := e.m.RemoveStagedFile(e.id, "a.pdf"); !errors.Is(err, ErrStagedPathRefused) {
		t.Fatalf("second remove: %v", err)
	}
	for _, bad := range []string{"../x", "", ".hidden", "a/b"} {
		if _, err := e.m.RemoveStagedFile(e.id, bad); !errors.Is(err, ErrStagedNameInvalid) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	// A symlink in the staging dir is never followed or treated as staged.
	outside := filepath.Join(t.TempDir(), "keep.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(e.s.stagingDirPath(), "link.txt")); err == nil {
		if _, err := e.m.RemoveStagedFile(e.id, "link.txt"); !errors.Is(err, ErrStagedPathRefused) {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := os.Stat(outside); err != nil {
			t.Fatal("the symlink target was touched")
		}
	}
	// Uploads off does not block removal.
	if _, err := e.m.StageFile(e.id, "b.pdf", []byte("b")); err != nil {
		t.Fatal(err)
	}
	e.allowed.Store(false)
	if _, err := e.m.RemoveStagedFile(e.id, "b.pdf"); err != nil {
		t.Fatalf("remove with uploads off: %v", err)
	}
	// A stopped session has nothing to remove.
	if err := e.m.Stop(e.id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.RemoveStagedFile(e.id, "b.pdf"); err == nil {
		t.Fatal("remove on a stopped session")
	}
}

func TestAttachFailureReasonOwnerCodes(t *testing.T) {
	for err, want := range map[error]string{
		ErrChooserCrossSite:  "cross_site",
		ErrDriverChanged:     "driver_changed",
		ErrStagedFileChanged: "staged_file_changed",
	} {
		if got := AttachFailureReason(err); got != want {
			t.Fatalf("%v: %q", err, got)
		}
	}
}
