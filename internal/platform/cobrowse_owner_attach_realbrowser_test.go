package platform

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// ownerAttachPage is a synthetic loopback page: a file input whose chosen file
// name the page writes into #name, a button that removes the input, and a form
// that posts the file to /upload.
const ownerAttachPage = `<!doctype html><title>owner attach</title>
<form id="form" method="post" action="/upload" enctype="multipart/form-data">
<input id="f" name="doc" type="file" style="position:absolute;left:0;top:0">
<button id="go" type="submit" style="position:absolute;left:0;top:40px">Send</button>
</form>
<button id="rm" style="position:absolute;left:120px;top:40px" onclick="document.getElementById('f').remove()">remove</button>
<p id="name" style="position:absolute;left:0;top:80px">none</p>
<script>document.getElementById('f').addEventListener('change', function(e){
document.getElementById('name').textContent = e.target.files.length ? e.target.files[0].name : 'none'})</script>`

// pendingChooserBound waits until the watcher has recorded a chooser and read
// its frame URL and loaderId, which an owner attach binds.
func pendingChooserBound(t *testing.T, m *CobrowseSessionManager, id string, what string) FileChooserPending {
	t.Helper()
	s, err := m.sessionForAction(id)
	if err != nil {
		t.Fatal(err)
	}
	var got FileChooserPending
	waitCond(t, 20*time.Second, what, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.chooser != nil && s.chooser.FrameURL != "" && s.chooser.LoaderID != "" {
			got = *s.chooser
			return true
		}
		return false
	})
	return got
}

func ownerRequest(p FileChooserPending) OwnerAttach {
	return OwnerAttach{ChooserID: p.ChooserID, BackendNodeID: p.BackendNodeID, TargetID: p.TargetID, Actor: "user"}
}

// clickChooser clicks the file input until a chooser is recorded: the tracked
// watcher may still be dialing the page right after a navigation.
func clickChooser(t *testing.T, m *CobrowseSessionManager, id, what string) FileChooserPending {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := m.Click(id, "#f", nil, nil); err != nil {
			t.Fatalf("click file input: %v", err)
		}
		inner := time.Now().Add(2 * time.Second)
		for time.Now().Before(inner) {
			if s, ok := m.SessionStatus(id); ok && s.FileChooser != nil {
				return pendingChooserBound(t, m, id, what)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// runOwnerAttachRealBrowser is S4's real-browser acceptance (citadel-cli#1739)
// on a local-mode, page-tracking manager:
//
//  1. an attach after a same-URL reload is refused, and the page sees no file;
//  2. RevalidateChooser clears a chooser whose input the page removed;
//  3. an attach to a live chooser delivers the bytes, and the page sees the
//     staged name.
//
// The OS-specific tests supply the manager.
func runOwnerAttachRealBrowser(t *testing.T, m *CobrowseSessionManager) {
	t.Helper()
	var mu sync.Mutex
	var got []receivedUpload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.Method == http.MethodPost && r.URL.Path == "/upload" {
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				http.Error(w, "bad form", 400)
				return
			}
			f, h, err := r.FormFile("doc")
			if err != nil {
				http.Error(w, "no file", 400)
				return
			}
			defer f.Close()
			b, _ := io.ReadAll(f)
			mu.Lock()
			got = append(got, receivedUpload{filename: h.Filename, body: b})
			mu.Unlock()
			fmt.Fprint(w, `<!doctype html><title>done</title><p id="ok">received</p>`)
			return
		}
		fmt.Fprint(w, ownerAttachPage)
	}))
	t.Cleanup(srv.Close)
	pageURL := srv.URL + "/"

	data := make([]byte, 32*1024)
	for i := range data {
		data[i] = byte(i * 13)
	}

	m.EnableLocalMode()
	m.EnableTargetTracking(nil, nil)
	m.SetFilesAllowed(func() bool { return true })
	st, err := m.StartSession(pageURL)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	waitCond(t, 30*time.Second, "the page with the file input", func() bool {
		_, err := m.Extract(st.ID, "#f", nil)
		return err == nil
	})
	if _, err := m.StageFile(st.ID, "doc.bin", data); err != nil {
		t.Fatalf("StageFile: %v", err)
	}
	pageName := func() string {
		r, err := m.Extract(st.ID, "#name", nil)
		if err != nil {
			return ""
		}
		return r.Text
	}

	// 1. A same-URL reload: the chooser captured before it is refused.
	stale := clickChooser(t, m, st.ID, "the first chooser")
	if _, err := m.Navigate(st.ID, pageURL); err != nil {
		t.Fatalf("reload: %v", err)
	}
	waitCond(t, 30*time.Second, "the reloaded page", func() bool {
		_, err := m.Extract(st.ID, "#f", nil)
		return err == nil
	})
	if _, err := m.OwnerAttachStagedFile(context.Background(), st.ID, ownerRequest(stale), "doc.bin"); err == nil {
		t.Fatal("an attach after a same-URL reload was accepted")
	}
	if n := pageName(); n != "none" {
		t.Fatalf("the reloaded page received a file: %q", n)
	}

	// 2. The page removes the input: RevalidateChooser clears the chooser.
	clickChooser(t, m, st.ID, "the second chooser")
	if _, err := m.Click(st.ID, "#rm", nil, nil); err != nil {
		t.Fatalf("click remove: %v", err)
	}
	waitCond(t, 10*time.Second, "the file input to be removed", func() bool {
		_, err := m.Extract(st.ID, "#f", nil)
		return err != nil
	})
	still, err := m.RevalidateChooser(context.Background(), st.ID)
	if err != nil || still {
		t.Fatalf("RevalidateChooser after removal: still=%v err=%v", still, err)
	}
	if s, _ := m.SessionStatus(st.ID); s.FileChooser != nil {
		t.Fatalf("the removed input's chooser is still pending: %+v", s.FileChooser)
	}

	// 3. A live chooser: the bytes arrive and the page sees the staged name.
	if _, err := m.Navigate(st.ID, pageURL); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	waitCond(t, 30*time.Second, "the page again", func() bool {
		_, err := m.Extract(st.ID, "#f", nil)
		return err == nil
	})
	live := clickChooser(t, m, st.ID, "the live chooser")
	if still, err := m.RevalidateChooser(context.Background(), st.ID); err != nil || !still {
		t.Fatalf("RevalidateChooser on a live chooser: still=%v err=%v", still, err)
	}
	file, err := m.OwnerAttachStagedFile(context.Background(), st.ID, ownerRequest(live), "doc.bin")
	if err != nil {
		t.Fatalf("owner attach: %v (%s)", err, AttachFailureReason(err))
	}
	if file.Name != "doc.bin" || file.Size != int64(len(data)) {
		t.Fatalf("attached %+v", file)
	}
	waitCond(t, 10*time.Second, "the page to see the staged name", func() bool { return pageName() == "doc.bin" })
	if s, _ := m.SessionStatus(st.ID); s.FileChooser != nil {
		t.Fatalf("the chooser should clear once its input is filled: %+v", s.FileChooser)
	}
	if _, err := m.Click(st.ID, "#go", nil, nil); err != nil {
		t.Fatalf("click submit: %v", err)
	}
	waitCond(t, 20*time.Second, "the server to receive the upload", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 1
	})
	mu.Lock()
	defer mu.Unlock()
	if got[0].filename != "doc.bin" || !bytes.Equal(got[0].body, data) {
		t.Fatalf("server received %q (%d bytes), want doc.bin with identical content", got[0].filename, len(got[0].body))
	}
}
