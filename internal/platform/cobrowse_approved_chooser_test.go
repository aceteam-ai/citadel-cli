package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

type approvedChooserEnv struct {
	m        *CobrowseSessionManager
	s        *cobrowseSession
	f        *fakeCDPServer
	ff       *fileInputFake
	id       string
	approval ApprovedChooserFill
	allowed  atomic.Bool
}

func newApprovedChooserEnv(t *testing.T) *approvedChooserEnv {
	t.Helper()
	f := startFakeCDPServer(t)
	f.listedURL = func() string { return portalURL }
	installFixedPortLauncher(t, f.port)
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	m.EnableTargetTracking(nil, nil)
	e := &approvedChooserEnv{m: m, f: f}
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
	// The fake page has no browser event stream. Install the same state that
	// a live tracked watcher records after verifying the frame tree.
	e.s.stopChooserWatch()
	e.s.mu.Lock()
	e.s.watchStopped = false
	e.s.watchTarget = "1"
	e.s.chooser = &FileChooserPending{BackendNodeID: 7, ChooserID: 1, TargetID: "1",
		FrameID: "R", FrameURL: portalURL, LoaderID: "load-1"}
	e.s.mu.Unlock()
	e.ff = &fileInputFake{frames: []fakeFrame{{ID: "R", URL: "https://portal.example/file?x=1", Fragment: "#step2", LoaderID: "load-1"}}}
	e.ff.install(f)
	data := []byte("staged document")
	if _, err := m.StageFile(st.ID, "a.pdf", data); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	e.approval = ApprovedChooserFill{BackendNodeID: 7, ChooserID: 1, TargetID: "1",
		ExpectedURL: portalURL, StagedSHA256: hex.EncodeToString(digest[:]), FilesAllowed: e.allowed.Load}
	return e
}

func (e *approvedChooserEnv) dispatches() int { return len(e.f.callsFor("DOM.setFileInputFiles")) }

func TestApprovedChooserOfferAndFill(t *testing.T) {
	e := newApprovedChooserEnv(t)
	o, ok := e.m.AIFileChooserOffer(e.id)
	if !ok || o.BackendNodeID != 7 || o.ChooserID != 1 || o.TargetID != "1" ||
		o.FrameURL != portalURL || o.FrameOrigin != "https://portal.example" || len(o.Staged) != 0 {
		t.Fatalf("offer=%+v ok=%v", o, ok)
	}
	if _, err := e.m.SetFileInputApproved(e.id, "a.pdf", e.approval); err != nil {
		t.Fatal(err)
	}
	if e.dispatches() != 1 {
		t.Fatalf("dispatches=%d", e.dispatches())
	}
	if _, ok := e.m.AIFileChooserOffer(e.id); ok {
		t.Fatal("filled chooser remained available")
	}
}

func TestApprovedChooserRefusesChangedAuthorityWithoutDispatch(t *testing.T) {
	tests := map[string]func(*testing.T, *approvedChooserEnv){
		"stale generation": func(_ *testing.T, e *approvedChooserEnv) { e.approval.ChooserID++ },
		"wrong node":       func(_ *testing.T, e *approvedChooserEnv) { e.approval.BackendNodeID++ },
		"target changed":   func(_ *testing.T, e *approvedChooserEnv) { e.approval.TargetID = "other" },
		"origin changed": func(_ *testing.T, e *approvedChooserEnv) {
			e.ff.mu.Lock()
			e.ff.frames[0].URL = "https://elsewhere.example/file"
			e.ff.mu.Unlock()
		},
		"cross site": func(_ *testing.T, e *approvedChooserEnv) {
			e.s.mu.Lock()
			e.s.chooser.CrossSite = true
			e.s.mu.Unlock()
		},
		"replacement chooser": func(_ *testing.T, e *approvedChooserEnv) {
			e.s.mu.Lock()
			next := *e.s.chooser
			next.ChooserID++
			e.s.chooser = &next
			e.s.mu.Unlock()
		},
		"revoked files": func(_ *testing.T, e *approvedChooserEnv) { e.allowed.Store(false) },
		"lost AI ownership": func(_ *testing.T, e *approvedChooserEnv) {
			e.s.mu.Lock()
			e.s.explicitHandoff = true
			e.s.mu.Unlock()
		},
		"lost watcher": func(_ *testing.T, e *approvedChooserEnv) {
			e.s.mu.Lock()
			e.s.watchStopped = true
			e.s.mu.Unlock()
		},
		"staged bytes changed": func(t *testing.T, e *approvedChooserEnv) {
			if err := os.WriteFile(filepath.Join(e.s.stagingDirPath(), "a.pdf"), []byte("changed"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			e := newApprovedChooserEnv(t)
			change(t, e)
			if _, err := e.m.SetFileInputApproved(e.id, "a.pdf", e.approval); err == nil {
				t.Fatal("changed authority was accepted")
			}
			if e.dispatches() != 0 {
				t.Fatal("a refused fill reached the browser")
			}
		})
	}
}

func TestApprovedChooserOfferRequiresVerifiedOrigin(t *testing.T) {
	for _, raw := range []string{"about:blank", "file:///private/upload", "https://user@portal.example/file", "https://portal.example\\@other.example/file"} {
		if got := verifiedChooserOrigin(raw); got != "" {
			t.Fatalf("%q was offered as origin %q", raw, got)
		}
	}
	e := newApprovedChooserEnv(t)
	e.s.mu.Lock()
	e.s.chooser.CrossSite = true
	e.s.mu.Unlock()
	if _, ok := e.m.AIFileChooserOffer(e.id); ok {
		t.Fatal("cross-site chooser was offered")
	}
}

func TestApprovedChooserNeedsLiveSession(t *testing.T) {
	e := newApprovedChooserEnv(t)
	if err := e.m.Stop(e.id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.SetFileInputApproved(e.id, "a.pdf", e.approval); err == nil || errors.Is(err, ErrChooserMismatch) {
		t.Fatalf("stopped session: %v", err)
	}
	if e.dispatches() != 0 {
		t.Fatal("a stopped session dispatched a file")
	}
}

func TestApprovedChooserFrameTreeRequiresSameOriginAndLoader(t *testing.T) {
	bound := FileChooserPending{FrameID: "F", FrameURL: "https://portal.example/form", LoaderID: "load-1"}
	for _, tc := range []struct {
		name   string
		frames []fakeFrame
		want   bool
	}{
		{"same origin", []fakeFrame{{ID: "R", URL: "https://portal.example/"}, {ID: "F", URL: bound.FrameURL, LoaderID: bound.LoaderID}}, true},
		{"different origin", []fakeFrame{{ID: "R", URL: "https://other.example/"}, {ID: "F", URL: bound.FrameURL, LoaderID: bound.LoaderID}}, false},
		{"same URL reload", []fakeFrame{{ID: "R", URL: "https://portal.example/"}, {ID: "F", URL: bound.FrameURL, LoaderID: "load-2"}}, false},
		{"unknown frame", []fakeFrame{{ID: "R", URL: "https://portal.example/"}}, false},
		{"unknown origin", []fakeFrame{{ID: "R", URL: "about:blank"}, {ID: "F", URL: bound.FrameURL, LoaderID: bound.LoaderID}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := &fenceCaller{frames: tc.frames}
			if got := checkChooserTree(caller, bound) == nil; got != tc.want {
				t.Fatalf("accepted=%v want=%v", got, tc.want)
			}
		})
	}
}
