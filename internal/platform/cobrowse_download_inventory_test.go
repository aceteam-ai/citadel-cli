package platform

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestSessionDownloadReadDeleteFailClosed(t *testing.T) {
	f := &fakeLauncher{}
	f.install(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 2)
	a, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	for _, st := range []CobrowseSessionStatus{a, b} {
		if err := os.Mkdir(filepath.Join(st.Profile, "downloads"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(a.Profile, "downloads")
	if err := os.WriteFile(filepath.Join(dir, "report.txt"), []byte("owned"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := m.ListSessionDownloads(a.ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("inventory: %+v, %v", files, err)
	}
	if _, err := m.Handoff(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ListSessionDownloads(a.ID); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("inventory during handoff: %v", err)
	}
	if _, data, err := m.ReadSessionDownload(a.ID, files[0].ID); !errors.Is(err, ErrHandedOff) || len(data) != 0 {
		t.Fatalf("read during handoff: %q, %v", data, err)
	}
	if err := m.DeleteSessionDownload(a.ID, files[0].ID); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("delete during handoff: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "report.txt")); err != nil || !bytes.Equal(data, []byte("owned")) {
		t.Fatalf("handoff changed the download: %q, %v", data, err)
	}
	if _, err := m.Resume(a.ID); err != nil {
		t.Fatal(err)
	}
	entry, data, err := m.ReadSessionDownload(a.ID, files[0].ID)
	if err != nil || entry.ID != files[0].ID || !bytes.Equal(data, []byte("owned")) {
		t.Fatalf("read: %+v %q %v", entry, data, err)
	}
	if _, _, err := m.ReadSessionDownload(b.ID, files[0].ID); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("cross-session id: %v", err)
	}
	if _, _, err := m.ReadSessionDownload(a.ID, "../report.txt"); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("path-shaped id: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(b.Profile, "downloads"), link); err == nil {
		if _, _, err := m.ReadSessionDownload(a.ID, downloadFileID(a.ID, "link")); err == nil {
			t.Fatal("symlink read accepted")
		}
		if err := m.DeleteSessionDownload(a.ID, downloadFileID(a.ID, "link")); err == nil {
			t.Fatal("symlink delete accepted")
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "partial.crdownload"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	files, err = m.ListSessionDownloads(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file.State == "in_progress" {
			if _, _, err := m.ReadSessionDownload(a.ID, file.ID); !errors.Is(err, ErrDownloadIncomplete) {
				t.Fatalf("partial read: %v", err)
			}
			if err := m.DeleteSessionDownload(a.ID, file.ID); !errors.Is(err, ErrDownloadIncomplete) {
				t.Fatalf("partial delete: %v", err)
			}
		}
	}
	large := filepath.Join(dir, "large.bin")
	if err := os.WriteFile(large, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(large, MaxCobrowseDownloadReadBytes+1); err != nil {
		t.Fatal(err)
	}
	files, err = m.ListSessionDownloads(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file.Name == "large.bin" {
			if _, _, err := m.ReadSessionDownload(a.ID, file.ID); !errors.Is(err, ErrDownloadTooLarge) {
				t.Fatalf("oversized read: %v", err)
			}
		}
	}
	if err := m.DeleteSessionDownload(a.ID, downloadFileID(a.ID, "report.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "report.txt")); !os.IsNotExist(err) {
		t.Fatalf("delete left file: %v", err)
	}
	if _, _, err := m.ReadSessionDownload(a.ID, downloadFileID(a.ID, "report.txt")); !errors.Is(err, ErrDownloadUnavailable) {
		t.Fatalf("deleted read: %v", err)
	}
	if err := m.Stop(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.ReadSessionDownload(a.ID, files[0].ID); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("stale session: %v", err)
	}
}

func TestSessionDownloadInventoryIsBoundedAndScoped(t *testing.T) {
	f := &fakeLauncher{}
	f.install(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 2)
	a, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	for _, st := range []CobrowseSessionStatus{a, b} {
		if err := os.Mkdir(filepath.Join(st.Profile, "downloads"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(a.Profile, "downloads", "aaa-report.pdf"), []byte("A"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.Profile, "downloads", "bbb-secret.pdf"), []byte("B"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := m.ListSessionDownloads(a.ID)
	if err != nil || len(files) != 1 || files[0].Name != "aaa-report.pdf" || files[0].Size != 1 || files[0].State != "completed" {
		t.Fatalf("session inventory: %+v, %v", files, err)
	}
	if files[0].ID == "aaa-report.pdf" || strings.Contains(files[0].ID, "/") {
		t.Fatalf("non-opaque id %q", files[0].ID)
	}
	if _, err := m.ListSessionDownloads("missing"); err == nil {
		t.Fatal("unknown session accepted")
	}
	if err := os.Symlink(filepath.Join(b.Profile, "downloads", "bbb-secret.pdf"), filepath.Join(a.Profile, "downloads", "link")); err == nil {
		if _, err := m.ListSessionDownloads(a.ID); err == nil {
			t.Fatal("symlink accepted")
		}
		if err := os.Remove(filepath.Join(a.Profile, "downloads", "link")); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < maxSessionDownloads; i++ {
		if err := os.WriteFile(filepath.Join(a.Profile, "downloads", fmt.Sprintf("file-%03d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.ListSessionDownloads(a.ID); err == nil {
		t.Fatal("excessive count accepted")
	}
}

func TestDownloadWatcherProgressReachesInventory(t *testing.T) {
	f := &fakeLauncher{}
	f.install(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 1)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.StopAll() })
	dir := filepath.Join(st.Profile, "downloads")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	guid := "12345678-1234-1234-1234-123456789abc"
	if err := os.WriteFile(filepath.Join(dir, guid+".crdownload"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	accepted := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	defer srv.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server := <-accepted
	defer server.Close()
	done, failed, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	progress := &sessionDownloadEvents{}
	m.mu.Lock()
	m.sessions[st.ID].proc.downloads = progress
	m.mu.Unlock()
	go watchSessionDownloads(client, dir, done, failed, stopped, progress)
	defer func() { close(stopped); client.Close(); <-done }()
	for _, event := range []map[string]any{
		{"method": "Browser.downloadWillBegin", "params": map[string]any{"guid": guid, "suggestedFilename": "report.pdf"}},
		{"method": "Browser.downloadProgress", "params": map[string]any{"guid": guid, "state": "inProgress", "receivedBytes": 4, "totalBytes": 8}},
	} {
		if err := server.WriteJSON(event); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.After(2 * time.Second)
	var progressID string
	for {
		files, err := m.ListSessionDownloads(st.ID)
		if err == nil && len(files) == 1 && files[0].Name == "report.pdf" && files[0].State == "in_progress" && files[0].ReceivedBytes == 4 && files[0].TotalBytes == 8 {
			progressID = files[0].ID
			break
		}
		select {
		case <-deadline:
			t.Fatalf("progress absent: %+v, %v", files, err)
		case <-time.After(time.Millisecond):
		}
	}
	if err := os.Rename(filepath.Join(dir, guid+".crdownload"), filepath.Join(dir, guid)); err != nil {
		t.Fatal(err)
	}
	if err := server.WriteJSON(map[string]any{"method": "Browser.downloadProgress", "params": map[string]any{"guid": guid, "state": "completed", "receivedBytes": 8, "totalBytes": 8}}); err != nil {
		t.Fatal(err)
	}
	deadline = time.After(2 * time.Second)
	for {
		files, err := m.ListSessionDownloads(st.ID)
		if err == nil && len(files) == 1 && files[0].State == "completed" && files[0].Name == "report.pdf" {
			if files[0].ID != progressID {
				t.Fatalf("download id changed after completion: %s -> %s", progressID, files[0].ID)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("completion absent: %+v, %v", files, err)
		case <-time.After(time.Millisecond):
		}
	}
	canceledGUID := "aaaaaaaa-1234-1234-1234-123456789abc"
	if err := os.WriteFile(filepath.Join(dir, canceledGUID+".crdownload"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, event := range []map[string]any{
		{"method": "Browser.downloadWillBegin", "params": map[string]any{"guid": canceledGUID, "suggestedFilename": "cancel.pdf"}},
		{"method": "Browser.downloadProgress", "params": map[string]any{"guid": canceledGUID, "state": "canceled"}},
	} {
		if err := server.WriteJSON(event); err != nil {
			t.Fatal(err)
		}
	}
	deadline = time.After(2 * time.Second)
	for {
		files, err := m.ListSessionDownloads(st.ID)
		if err == nil && len(files) == 2 && files[0].Name == "cancel.pdf" && files[0].State == "canceled" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("cancellation absent: %+v, %v", files, err)
		case <-time.After(time.Millisecond):
		}
	}
	if err := server.WriteJSON(map[string]any{"method": "Browser.downloadProgress", "params": map[string]any{"guid": canceledGUID, "state": "unexpected"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-failed:
	case <-time.After(2 * time.Second):
		t.Fatal("unknown download state did not fail closed")
	}
}
