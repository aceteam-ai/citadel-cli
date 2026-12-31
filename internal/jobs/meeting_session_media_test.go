package jobs

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

// fakeMeetingSession stands in for platform.MeetingSessionContainer.
type fakeMeetingSession struct {
	base      string
	cdpPort   int
	verifyErr error
	closeErr  error
	closes    atomic.Int32
}

func (s *fakeMeetingSession) BaseURL() string                 { return s.base }
func (s *fakeMeetingSession) CDPHostPort() int                { return s.cdpPort }
func (s *fakeMeetingSession) VerifyCDP(context.Context) error { return s.verifyErr }
func (s *fakeMeetingSession) Close() error {
	s.closes.Add(1)
	return s.closeErr
}

func sessionMediaWith(s *fakeMeetingSession, launchErr error, gotPurpose, gotDir *string) *containerMedia {
	return newSessionContainerMedia("meeting", "m1", "/ws/meetings", "meetings/m1.wav", "/ws/meetings/m1.wav", time.Minute,
		func(_ context.Context, purpose, dir string) (meetingSession, error) {
			if gotPurpose != nil {
				*gotPurpose, *gotDir = purpose, dir
			}
			if launchErr != nil {
				return nil, launchErr
			}
			return s, nil
		})
}

func TestSessionContainerMediaLaunchFailureIsARefusal(t *testing.T) {
	m := sessionMediaWith(nil, errors.New("engine down"), nil, nil)
	if _, err := m.StartContext(context.Background()); !errors.Is(err, ErrMeetingStartRefused) {
		t.Fatalf("want a refusal, got %v", err)
	}
	if err := m.CloseContext(context.Background()); err != nil {
		t.Fatalf("nothing launched, nothing to close: %v", err)
	}
}

// meetingdStub answers POST /sessions with created and counts DELETEs.
func meetingdStub(t *testing.T, created string, deletes *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(created))
		case http.MethodDelete:
			deletes.Add(1)
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSessionContainerMediaRefusesUnsandboxedSession(t *testing.T) {
	var deletes atomic.Int32
	srv := meetingdStub(t, `{"session_id":"m1","browser":"chromium","sandboxed":false}`, &deletes)
	s := &fakeMeetingSession{base: srv.URL, cdpPort: 1}
	var purpose, dir string
	m := sessionMediaWith(s, nil, &purpose, &dir)
	_, err := m.StartContext(context.Background())
	if !errors.Is(err, ErrMeetingStartRefused) || !strings.Contains(err.Error(), "sandboxed") {
		t.Fatalf("want a sandbox refusal, got %v", err)
	}
	if purpose != "meeting" || dir != "/ws/meetings" {
		t.Fatalf("launch got purpose %q dir %q", purpose, dir)
	}
	if deletes.Load() < 1 || s.closes.Load() != 1 {
		t.Fatalf("the session and container must be removed: deletes=%d closes=%d", deletes.Load(), s.closes.Load())
	}
	if m.session != nil {
		t.Fatal("a removed container must be forgotten")
	}
}

func TestSessionContainerMediaUsesItsOwnPortsAndRemovesContainerOnCancel(t *testing.T) {
	var deletes atomic.Int32
	srv := meetingdStub(t, `{"session_id":"m1","browser":"chromium","sandboxed":true}`, &deletes)
	probe := make(chan struct{}, 1)
	cdp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case probe <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer cdp.Close()
	s := &fakeMeetingSession{base: srv.URL, cdpPort: cdp.Listener.Addr().(*net.TCPAddr).Port}
	m := sessionMediaWith(s, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := m.StartContext(ctx)
		done <- err
	}()
	select {
	case <-probe: // the CDP probe reached this session's own port
	case <-time.After(2 * time.Second):
		t.Fatal("CDP readiness did not use the session's port")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrMeetingStartRefused) {
			t.Fatalf("want cancelled refusal after a confirmed removal, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("start did not return on cancel")
	}
	if s.closes.Load() != 1 {
		t.Fatalf("container must be removed once, got %d", s.closes.Load())
	}
}

func TestSessionContainerMediaRemovalFailureIsNotARefusal(t *testing.T) {
	var deletes atomic.Int32
	srv := meetingdStub(t, `{"session_id":"m1","browser":"chromium","sandboxed":false}`, &deletes)
	s := &fakeMeetingSession{base: srv.URL, cdpPort: 1, closeErr: errors.New("rm failed")}
	m := sessionMediaWith(s, nil, nil, nil)
	_, err := m.StartContext(context.Background())
	if err == nil || errors.Is(err, ErrMeetingStartRefused) {
		t.Fatalf("a container that may remain is not a refusal, got %v", err)
	}
	// Execute's deferred close retries the removal.
	s.closeErr = nil
	if err := m.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.closes.Load() != 2 {
		t.Fatalf("closes = %d, want a retry", s.closes.Load())
	}
	if err := m.CloseContext(context.Background()); err != nil || s.closes.Load() != 2 {
		t.Fatal("a confirmed removal must not be repeated")
	}
}

func TestSessionContainerMediaCloseReportsRemoval(t *testing.T) {
	var deletes atomic.Int32
	srv := meetingdStub(t, "", &deletes)
	s := &fakeMeetingSession{base: srv.URL, closeErr: errors.New("rm failed")}
	m := sessionMediaWith(s, nil, nil, nil)
	m.session, m.base = s, s.base
	if err := m.CloseContext(context.Background()); err == nil {
		t.Fatal("a failed removal is unconfirmed teardown")
	}
	if deletes.Load() != 1 {
		t.Fatalf("the meetingd session is deleted first, deletes=%d", deletes.Load())
	}
}

func TestDefaultSelectMediaPrefersSessionContainer(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "ws")
	h := &MeetingJoinHandler{
		WorkspaceDir:         ws,
		sessionRuntimeReady:  func() error { return nil },
		containerHealthProbe: func() bool { t.Error("the shared module is not probed"); return true },
	}
	m, ok := h.defaultSelectMedia(meetingJoinParams{MeetingID: "m1"}).(*containerMedia)
	if !ok || !m.perSession() {
		t.Fatalf("want a per-session container media, got %T", m)
	}
	if fi, err := os.Stat(filepath.Join(ws, "meetings")); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("meetings dir must exist owner-only: %v", err)
	}
	if m.base != "" || m.cdpPort != 0 {
		t.Fatal("no fixed ports before launch")
	}
	if transcodeTargetFor(m) != transcodeInRuntimeImage {
		t.Fatal("per-session backup transcodes in the runtime image")
	}

	h.sessionRuntimeReady = func() error { return errors.New("no runtime") }
	h.containerHealthProbe = func() bool { return true }
	legacy, ok := h.defaultSelectMedia(meetingJoinParams{MeetingID: "m1"}).(*containerMedia)
	if !ok || legacy.perSession() || transcodeTargetFor(legacy) != transcodeInSharedModule {
		t.Fatal("without the runtime the shared module is used")
	}
}

func TestUploadAudioBackupTranscodesInRuntimeImage(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "meetings"), 0o700); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	var gotDir, gotIn, gotOut string
	var ran []string
	h := &MeetingJoinHandler{
		WorkspaceDir:       ws,
		AudioBackupEnabled: true,
		backupHTTPClient:   srv.Client(),
		backupCreds:        func() (string, string) { return srv.URL, "tok" },
		transcodeArgs: func(dir, in, out string, kbps int) ([]string, error) {
			gotDir, gotIn, gotOut = dir, in, out
			return []string{"run", "--rm", "img"}, nil
		},
		runDockerExec: func(_ context.Context, args ...string) ([]byte, error) {
			ran = args
			return nil, os.WriteFile(meetingOpusPath(ws, "m/1"), []byte("opus"), 0o600)
		},
	}
	if !h.uploadAudioBackup(JobContext{}, &nexus.Job{ID: "j"}, meetingJoinParams{MeetingID: "m/1"}, transcodeInRuntimeImage) {
		t.Fatal("backup should succeed")
	}
	if gotDir != filepath.Join(ws, "meetings") || gotIn != "m_1.wav" || gotOut != "m_1.opus" {
		t.Fatalf("transcode inputs dir=%q in=%q out=%q", gotDir, gotIn, gotOut)
	}
	if strings.Join(ran, " ") != "run --rm img" {
		t.Fatalf("ran %v", ran)
	}
	for _, a := range ran {
		if a == meetingContainerName {
			t.Fatal("must not exec into the shared module")
		}
	}

	h.transcodeArgs = func(string, string, string, int) ([]string, error) { return nil, errors.New("no runtime") }
	ran = nil
	if h.uploadAudioBackup(JobContext{}, &nexus.Job{ID: "j"}, meetingJoinParams{MeetingID: "m/1"}, transcodeInRuntimeImage) || ran != nil {
		t.Fatal("no runtime image: skip the backup without running anything")
	}
}
