// cmd/local_setup_handoff_test.go
//
// App-hosted setup handoff tests (citadel-cli#2162): the desktop app is
// missing, and stdin EOF during an enrollment still runs the rollback.
package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
)

func TestFocusInstalledDesktopAppUnavailable(t *testing.T) {
	err := focusInstalledDesktopApp(filepath.Join(t.TempDir(), "citadel"))
	if !errors.Is(err, errDesktopAppUnavailable) {
		t.Fatalf("missing desktop app error = %v, want errDesktopAppUnavailable", err)
	}
}

func TestSecondSetupServesBrowserWhenDesktopAppIsMissing(t *testing.T) {
	home := t.TempDir()
	d := localSetupDeps{
		stateDir: func() string { return home },
		env:      func() harnessEnv { return harnessEnv{goos: "linux", home: home} },
		exe:      "citadel",
		now:      time.Now,
		openURL:  func(string) error { return nil },
		focusApp: func() error { return errDesktopAppUnavailable },
		doctor:   func(bool) []localviewer.SetupCheck { return nil },
	}
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	appDone := make(chan error, 1)
	go func() {
		appDone <- runAppHostedLocalSetup(context.Background(), d, outWriter, inReader)
		_ = outWriter.Close()
	}()
	line, err := bufio.NewReader(outReader).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var handshake struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(line, &handshake); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !localviewer.AppHostedSetupActive(ctx, home, nil) {
		t.Fatal("the app-hosted setup server was not reported active")
	}

	opened := make(chan struct{}, 1)
	d.openURL = func(string) error {
		select {
		case opened <- struct{}{}:
		default:
		}
		return nil
	}
	browserDone := make(chan error, 1)
	go func() { browserDone <- runLocalSetup(ctx, d, io.Discard) }()
	select {
	case <-opened:
	case <-time.After(3 * time.Second):
		t.Fatal("the fallback browser setup never opened a browser")
	}
	if !localviewer.AppHostedSetupActive(ctx, home, nil) {
		t.Fatal("the browser setup replaced the live app-hosted server")
	}
	cancel()
	if err := <-browserDone; err != nil {
		t.Fatal(err)
	}
	postCtx, postCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer postCancel()
	if !localviewer.AppHostedSetupActive(postCtx, home, nil) {
		t.Fatal("the browser setup removed the app-hosted token file on exit")
	}

	_ = inWriter.Close()
	if err := <-appDone; err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, outReader)
}

func TestAppHostedStdinEOFRollsBackInFlightEnrollment(t *testing.T) {
	home := t.TempDir()
	rolledBack := make(chan struct{})
	d := localSetupDeps{
		stateDir: func() string { return home },
		env:      func() harnessEnv { return harnessEnv{goos: "linux", home: home} },
		exe:      "citadel",
		now:      time.Now,
		openURL:  func(string) error { return nil },
		doctor:   func(bool) []localviewer.SetupCheck { return nil },
		enroll: func(ctx context.Context, _ enrollOptions) (*enrollResult, error) {
			<-ctx.Done()
			// A rollback the core needs a moment to finish, so Shutdown must
			// still be waiting when stdin reaches EOF.
			time.Sleep(200 * time.Millisecond)
			close(rolledBack)
			return nil, &enrollError{Kind: enrollCanceled, Err: ctx.Err()}
		},
		enrollOptions: func() enrollOptions {
			return enrollOptions{AuthServiceURL: "https://auth.example.test", ConfigDir: filepath.Join(home, "node")}
		},
	}
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runAppHostedLocalSetup(context.Background(), d, outWriter, inReader)
		_ = outWriter.Close()
	}()
	line, err := bufio.NewReader(outReader).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var handshake struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(line, &handshake); err != nil {
		t.Fatal(err)
	}
	idx := strings.Index(handshake.URL, "/open?")
	if idx < 0 {
		t.Fatalf("handshake URL %q has no /open link", handshake.URL)
	}
	base := handshake.URL[:idx]
	resp, err := http.Get(handshake.URL)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if len(resp.Cookies()) != 1 {
		t.Fatalf("opening the setup page set %d cookies", len(resp.Cookies()))
	}
	m := regexp.MustCompile(`name="bearer" content="([0-9a-f]+)"`).FindSubmatch(page)
	if resp.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("setup page status = %d", resp.StatusCode)
	}
	req, err := http.NewRequest(http.MethodPost, base+"/api/setup/enroll/start", strings.NewReader(`{"confirm":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", base)
	req.Header.Set("X-Citadel-CSRF", string(m[1]))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(resp.Cookies()[0])
	started, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	started.Body.Close()
	if started.StatusCode != http.StatusOK {
		t.Fatalf("enrollment start status = %d", started.StatusCode)
	}

	_ = inWriter.Close()
	select {
	case err := <-done:
		t.Fatalf("setup stopped before the in-flight enrollment rolled back: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("setup did not stop after stdin EOF")
	}
	select {
	case <-rolledBack:
	default:
		t.Fatal("stdin EOF dropped the in-flight enrollment without its rollback")
	}
	_, _ = io.Copy(io.Discard, outReader)
}
