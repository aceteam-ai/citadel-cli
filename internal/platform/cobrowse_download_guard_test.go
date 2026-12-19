package platform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestConfigureSessionDownloadsWatcherFailure(t *testing.T) {
	const browserID = "test-browser"
	commands := make(chan map[string]any, 1)
	accepted := make(chan *websocket.Conn, 1)
	release := make(chan struct{})
	var port int
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://127.0.0.1:%d/devtools/browser/%s"}`, port, browserID)
	})
	mux.HandleFunc("/devtools/browser/"+browserID, func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		var command struct {
			ID     int            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := conn.ReadJSON(&command); err == nil {
			commands <- command.Params
			if command.Method == "Browser.setDownloadBehavior" {
				_ = conn.WriteJSON(map[string]any{"id": command.ID, "result": map[string]any{}})
			}
		}
		accepted <- conn
		<-release
		conn.Close()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(func() { close(release); srv.Close() })
	var err error
	port, err = strconv.Atoi(strings.TrimPrefix(srv.URL, "http://127.0.0.1:"))
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(trustedBaseDir(t), "session")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	proc := &cobrowseProc{debugPort: port, browserID: browserID, stop: func() error { return nil }}
	if err := configureSessionDownloads(proc, profile); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proc.stop() })
	select {
	case params := <-commands:
		if params["behavior"] != "allowAndName" || params["downloadPath"] != filepath.Join(profile, "downloads") {
			t.Fatalf("wrong download policy: %v", params)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("download policy command was not observed")
	}
	conn := <-accepted
	conn.Close()
	select {
	case <-proc.downloadFailed:
	case <-time.After(2 * time.Second):
		t.Fatal("lost CDP connection did not fail the download watcher")
	}
}

func TestConfigureSessionDownloadsDeny(t *testing.T) {
	const browserID = "test-browser"
	commands := make(chan map[string]any, 1)
	accepted := make(chan *websocket.Conn, 1)
	var port int
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://127.0.0.1:%d/devtools/browser/%s"}`, port, browserID)
	})
	mux.HandleFunc("/devtools/browser/"+browserID, func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		accepted <- conn
		var command struct {
			ID     int            `json:"id"`
			Params map[string]any `json:"params"`
		}
		if err := conn.ReadJSON(&command); err == nil {
			commands <- command.Params
			_ = conn.WriteJSON(map[string]any{"id": command.ID, "result": map[string]any{}})
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var err error
	port, err = strconv.Atoi(strings.TrimPrefix(srv.URL, "http://127.0.0.1:"))
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(trustedBaseDir(t), "session")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	proc := &cobrowseProc{debugPort: port, browserID: browserID, stop: func() error { return nil }}
	if err := configureSessionDownloadsPolicy(proc, profile, true); err != nil {
		t.Fatal(err)
	}
	defer proc.stop()
	params := <-commands
	if params["behavior"] != "deny" || params["downloadPath"] != nil || params["eventsEnabled"] != true {
		t.Fatalf("deny policy not armed: %v", params)
	}
	conn := <-accepted
	defer conn.Close()
}

func TestDownloadDenyPropagatesToLauncher(t *testing.T) {
	f := &fakeLauncher{}
	f.install(t)
	launch := launchCobrowseProc
	armed := false
	launchCobrowseProc = func(profileDir, startURL string, lo LaunchOptions) (*cobrowseProc, error) {
		armed = lo.DownloadDeny
		return launch(profileDir, startURL, lo)
	}
	t.Cleanup(func() { launchCobrowseProc = launch })
	m := newCobrowseSessionManager(trustedBaseDir(t), 1)
	st, err := m.StartSessionWithDownloadDeny("", nil, nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Stop(st.ID) })
	if !armed {
		t.Fatal("download deny policy was not passed to launcher")
	}
	m.mu.Lock()
	denied := m.sessions[st.ID].downloadDeny
	m.mu.Unlock()
	if !denied {
		t.Fatal("session lost download deny policy")
	}
}

func TestDownloadDenyLaunchStaysWithManagedWorker(t *testing.T) {
	e := newEgressEnv(t)
	prevRunner, prevDetached := activeBrowserRunner, detachedWorker.Load()
	consulted := 0
	activeBrowserRunner = choosingRunner{consulted: &consulted}
	detachedWorker.Store(true)
	t.Cleanup(func() { activeBrowserRunner = prevRunner; detachedWorker.Store(prevDetached) })

	m := adoptMgr(trustedBaseDir(t))
	defer m.StopAll()
	st, err := m.StartSessionWithDownloadDeny("", nil, nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if lo := e.last(); !lo.DownloadDeny || lo.Detach || lo.UseContainer {
		t.Fatalf("deny browser can outlive its policy watcher: %+v", lo)
	}
	if consulted != 0 {
		t.Fatalf("deny browser consulted the container chooser %d times", consulted)
	}
	m.mu.Lock()
	s := m.sessions[st.ID]
	m.mu.Unlock()
	s.mu.Lock()
	workDir, profile := s.workDir, s.profile
	s.mu.Unlock()
	if workDir != profile {
		t.Fatalf("deny browser work dir = %q, want host profile %q", workDir, profile)
	}
}

func TestDownloadDenyStopsOnManagedShutdown(t *testing.T) {
	newScopeEnv(t)
	m := adoptMgr(trustedBaseDir(t))
	st, err := m.StartSessionWithDownloadDeny("", nil, nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	s := m.sessions[st.ID]
	m.mu.Unlock()
	stopped := false
	s.mu.Lock()
	s.proc.stop = func() error { stopped = true; return nil }
	s.mu.Unlock()
	if err := m.ShutdownSessions(); err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Fatal("download-deny browser survived its policy watcher")
	}
}

func TestDownloadDenyStopsBeforeSelfRestart(t *testing.T) {
	newAdoptEnv(t)
	(&fakeLauncher{}).install(t)
	m := adoptMgr(trustedBaseDir(t))
	st, err := m.StartSessionWithDownloadDeny("", nil, nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	s := m.sessions[st.ID]
	m.mu.Unlock()
	stopped := false
	s.mu.Lock()
	s.proc.stop = func() error { stopped = true; return nil }
	s.mu.Unlock()
	m.prepareSelfRestart(EndedReasonNodeUpdate, "restart")
	if !stopped {
		t.Fatal("download-deny browser survived self-restart")
	}
}

func TestDownloadDenyStartsBlankBeforeFirstNavigation(t *testing.T) {
	e := newEgressEnv(t)
	var seen map[string]bool
	e.workDir = func(profileDir string) {
		seen = map[string]bool{}
		for _, name := range []string{"Default/Sessions", "Default/Current Tabs", "Default/Last Session", "Profile 1/Sessions", "Default/Cookies"} {
			if _, err := os.Stat(filepath.Join(profileDir, name)); err == nil {
				seen[name] = true
			}
		}
	}
	m := adoptMgr(trustedBaseDir(t))
	defer m.StopAll()
	const startURL = "https://example.test/download"
	if _, err := m.StartSessionWithDownloadDeny(startURL, restoreProfile{}, nil, 0, 0); err != nil {
		t.Fatal(err)
	}
	if !e.last().DownloadDeny {
		t.Fatal("launch did not receive the deny policy")
	}
	if got := e.eventList(); strings.Join(got, "|") != "launch about:blank|navigate "+startURL {
		t.Fatalf("start URL loaded before the deny policy: %v", got)
	}
	if !seen["Default/Cookies"] {
		t.Fatal("profile cookies were removed")
	}
	for _, name := range []string{"Default/Sessions", "Default/Current Tabs", "Default/Last Session", "Profile 1/Sessions"} {
		if seen[name] {
			t.Fatalf("saved tab %s could load before the deny policy", name)
		}
	}
}

func TestPrivateSessionDownloadsDir(t *testing.T) {
	path := filepath.Join(trustedBaseDir(t), "session", "downloads")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if !privateSessionDownloadsDir(path) {
		t.Fatal("private download directory was refused")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if privateSessionDownloadsDir(path) {
			t.Fatal("directory readable by other users was accepted")
		}
	}
	if privateSessionDownloadsDir(filepath.Join(path, "missing")) {
		t.Fatal("missing download directory was accepted")
	}
}

func TestDeleteLiveRecordGenerationPreservesRecoveryDecision(t *testing.T) {
	regDir := trustedBaseDir(t)
	const id = "cb-1234"
	rec := sessionRecord{ID: id, State: RecordExpired, Generation: 1}
	if err := saveRecord(regDir, rec); err != nil {
		t.Fatal(err)
	}
	deleteLiveRecordGeneration(regDir, id, 1)
	if got, err := loadRecord(regDir, id); err != nil || got.State != RecordExpired {
		t.Fatalf("expired recovery record was removed: %+v, %v", got, err)
	}
	rec.State, rec.Generation = RecordLive, 2
	if err := saveRecord(regDir, rec); err != nil {
		t.Fatal(err)
	}
	deleteLiveRecordGeneration(regDir, id, 1)
	if got, err := loadRecord(regDir, id); err != nil || got.Generation != 2 {
		t.Fatalf("newer owner's record was removed: %+v, %v", got, err)
	}
	deleteLiveRecordGeneration(regDir, id, 2)
	if _, err := loadRecord(regDir, id); !os.IsNotExist(err) {
		t.Fatalf("current live record was not removed: %v", err)
	}
}

func TestWatchSessionDownloadsDisconnect(t *testing.T) {
	for _, intentional := range []bool{false, true} {
		name := "unexpected"
		if intentional {
			name = "intentional"
		}
		t.Run(name, func(t *testing.T) {
			accepted := make(chan *websocket.Conn, 1)
			release := make(chan struct{})
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				accepted <- conn
				<-release
				conn.Close()
			}))
			t.Cleanup(func() { close(release); srv.Close() })
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			serverConn := <-accepted
			done := make(chan struct{})
			failed := make(chan struct{})
			stopped := make(chan struct{})
			go watchSessionDownloads(client, t.TempDir(), done, failed, stopped, nil)
			if intentional {
				close(stopped)
				client.Close()
			} else {
				serverConn.Close()
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("download watcher did not exit")
			}
			select {
			case <-failed:
				if intentional {
					t.Fatal("normal stop reported a watcher failure")
				}
			default:
				if !intentional {
					t.Fatal("unexpected disconnect did not report a watcher failure")
				}
			}
		})
	}
}

func TestCobrowseSessionDownloadWatcherFailureStopsSession(t *testing.T) {
	f := &fakeLauncher{}
	f.install(t)
	launch := launchCobrowseProc
	failed := make(chan struct{})
	stopped := make(chan struct{})
	launchCobrowseProc = func(profileDir, startURL string, lo LaunchOptions) (*cobrowseProc, error) {
		proc, err := launch(profileDir, startURL, lo)
		if err != nil {
			return nil, err
		}
		innerStop := proc.stop
		proc.downloadFailed, proc.downloadStopped = failed, stopped
		proc.stop = func() error {
			close(stopped)
			return innerStop()
		}
		return proc, nil
	}
	t.Cleanup(func() { launchCobrowseProc = launch })
	m := newCobrowseSessionManager(trustedBaseDir(t), 2)
	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	close(failed)
	deadline := time.After(2 * time.Second)
	for {
		m.mu.Lock()
		_, present := m.sessions[st.ID]
		m.mu.Unlock()
		if !present {
			break
		}
		select {
		case <-deadline:
			t.Fatal("session stayed live after its download watcher failed")
		case <-time.After(10 * time.Millisecond):
		}
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("browser process was not stopped")
	}
}
