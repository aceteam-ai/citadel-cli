package cobrowsestream

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsepagesignals"
	"github.com/gorilla/websocket"
)

func TestRecordingOriginRequiresExactWebOrigin(t *testing.T) {
	for _, raw := range []string{"", "http://fixture.test/path", "https://fixture.test?x=1", "http://user@fixture.test", "file:///tmp/page", "https://fixture.test#x", "https://:443", "https://fixture.test:", "https://fixture.test:0", "https://fixture.test:65536", "https://fixture.test:abc"} {
		if _, err := validateRecordingOrigin(raw); err == nil {
			t.Fatalf("accepted origin %q", raw)
		}
	}
	if got, err := validateRecordingOrigin("https://fixture.test:8443"); err != nil || got != "https://fixture.test:8443" {
		t.Fatalf("valid origin = %q, %v", got, err)
	}
}

func TestFrameCaptureRefusesInitialOffOrigin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	chrome := newFakeChrome()
	chrome.frameURL = "https://other.test/"
	defer chrome.close()
	start := time.Now()
	artifacts, err := NewRecordingArtifacts(t.TempDir(), "initial", start)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
	if err != nil {
		t.Fatal(err)
	}
	if source, err := StartFrameCapture(context.Background(), chrome.wsURL(), "http://fixture.test", recorder); !errors.Is(err, errRecordingOffOrigin) {
		if source != nil {
			_ = source.Close()
		}
		t.Fatalf("initial origin = %v, want off-origin refusal", err)
	}
	if err := recorder.Stop(time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestFrameCaptureChecksSignalsBeforeEachHeldFrame(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	for _, tc := range []struct {
		name   string
		signal int32
		want   error
	}{
		{"credential_field", 1, errRecordingCredentialField},
		{"unreadable_signal", 2, errRecordingSignalUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chrome := newFakeChrome()
			var signal atomic.Int32
			chrome.evaluateValue = func(expr string) any {
				if expr != cobrowsepagesignals.Script {
					return 12.5
				}
				switch signal.Load() {
				case 1:
					return map[string]any{"p": true}
				case 2:
					return nil
				default:
					return map[string]any{"p": false}
				}
			}
			defer chrome.close()
			cdp, err := dialCDPURL(chrome.wsURL(), nil, maxCDPMessageBytes)
			if err != nil {
				t.Fatal(err)
			}
			defer cdp.Close()
			start := time.Now()
			artifacts, err := NewRecordingArtifacts(t.TempDir(), "per-frame", start)
			if err != nil {
				t.Fatal(err)
			}
			recorder, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
			if err != nil {
				t.Fatal(err)
			}
			source := &FrameCapture{cdp: cdp, recorder: recorder, allowedOrigin: "http://fixture.test"}
			failures := make(chan error, 1)
			frame := screencastFrame{jpeg: []byte{0xff, 0xd8, 0xff, 0xd9}}
			source.onVerifiedFrame(context.Background(), frame, failures)
			recorder.hold.mu.Lock()
			pending := len(recorder.hold.frames)
			recorder.hold.mu.Unlock()
			if pending != 1 {
				t.Fatalf("allowed frame holdback count = %d, want 1", pending)
			}
			signal.Store(tc.signal)
			source.onVerifiedFrame(context.Background(), frame, failures)
			select {
			case err := <-failures:
				if !errors.Is(err, tc.want) {
					t.Fatalf("frame gate error = %v, want %v", err, tc.want)
				}
			default:
				t.Fatal("unsafe frame did not fail immediately")
			}
			recorder.hold.mu.Lock()
			pending, paused := len(recorder.hold.frames), recorder.hold.paused
			recorder.hold.mu.Unlock()
			if pending != 0 || !paused || source.captureAllowed() {
				t.Fatalf("unsafe frame kept holdback: pending=%d paused=%v allowed=%v", pending, paused, source.captureAllowed())
			}
			if err := recorder.Stop(time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFrameCaptureLatchesFastOriginBounce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	chrome := newFakeChrome()
	chrome.totalFrames = 1
	defer chrome.close()
	start := time.Now()
	root := t.TempDir()
	artifacts, err := NewRecordingArtifacts(root, "bounce", start)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
	if err != nil {
		t.Fatal(err)
	}
	source, err := StartFrameCapture(context.Background(), chrome.wsURL(), "http://fixture.test", recorder)
	if err != nil {
		t.Fatal(err)
	}
	chrome.waitConnRegistered(t)
	chrome.mu.Lock()
	var conn *websocket.Conn
	for _, candidate := range chrome.conns {
		if candidate != nil {
			conn = candidate
			break
		}
	}
	chrome.mu.Unlock()
	if conn == nil {
		t.Fatal("missing recorder connection")
	}
	// The frame-tree reply stays on the allowed origin throughout the bounce.
	// A polling-only guard therefore cannot see the unsafe commit.
	for _, raw := range []string{"https://other.test/", "http://fixture.test/"} {
		chrome.wJSON(conn, map[string]any{"method": "Page.frameNavigated", "params": map[string]any{"frame": map[string]any{"id": "synthetic-frame", "url": raw}}})
	}
	select {
	case <-source.done:
	case <-time.After(2 * time.Second):
		_ = source.Close()
		t.Fatal("fast origin bounce did not stop capture")
	}
	if err := source.Close(); !errors.Is(err, errRecordingOffOrigin) {
		t.Fatalf("bounce error = %v", err)
	}
	if source.captureAllowed() {
		t.Fatal("capture unlatched after returning to allowed origin")
	}
	// A frame already in the verification worker must still be refused by its
	// final callback after the navigation latch has closed.
	source.cdp.onFrame(screencastFrame{jpeg: fakeJPEG(t)})
	recorder.hold.mu.Lock()
	pending, paused := len(recorder.hold.frames), recorder.hold.paused
	recorder.hold.mu.Unlock()
	if pending != 0 || !paused {
		t.Fatalf("held frames after bounce: pending=%d paused=%v", pending, paused)
	}
	if err := recorder.Stop(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "captures", "bounce", "seg-001.webm")); !os.IsNotExist(err) {
		t.Fatalf("off-origin frame reached encoder: %v", err)
	}
}

func TestFrameCaptureDropsHeldFramesOnOriginTransition(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	for _, tc := range []struct {
		name, nextURL string
		signal        int32
		want          error
	}{
		{"direct_navigation", "https://login.test/", 0, errRecordingOffOrigin},
		{"unreadable_navigation", "about:blank", 0, errRecordingOriginUnreadable},
		{"credential_field", "http://fixture.test/", 1, errRecordingCredentialField},
		{"unreadable_signal", "http://fixture.test/", 2, errRecordingSignalUnreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chrome := newFakeChrome()
			chrome.totalFrames = 1
			var signal atomic.Int32
			chrome.evaluateValue = func(expr string) any {
				if expr != cobrowsepagesignals.Script {
					return 12.5
				}
				switch signal.Load() {
				case 1:
					return map[string]any{"t": "Sign in", "p": true}
				case 2:
					return nil
				default:
					return map[string]any{"t": "Demo", "p": false}
				}
			}
			defer chrome.close()
			root := t.TempDir()
			start := time.Now()
			artifacts, err := NewRecordingArtifacts(root, "origin", start)
			if err != nil {
				t.Fatal(err)
			}
			recorder, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
			if err != nil {
				t.Fatal(err)
			}
			source, err := StartFrameCapture(context.Background(), chrome.wsURL(), "http://fixture.test", recorder)
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.After(3 * time.Second)
			for {
				recorder.hold.mu.Lock()
				pending := len(recorder.hold.frames)
				recorder.hold.mu.Unlock()
				if pending > 0 {
					break
				}
				select {
				case <-deadline:
					_ = source.Close()
					t.Fatal("no frame reached the holdback")
				case <-time.After(10 * time.Millisecond):
				}
			}
			chrome.mu.Lock()
			chrome.frameURL = tc.nextURL
			chrome.mu.Unlock()
			signal.Store(tc.signal)
			select {
			case <-source.done:
			case <-time.After(2 * time.Second):
				_ = source.Close()
				t.Fatal("origin change did not stop capture")
			}
			if err := source.Close(); !errors.Is(err, tc.want) {
				t.Fatalf("origin failure = %v, want %v", err, tc.want)
			}
			recorder.hold.mu.Lock()
			pending, paused := len(recorder.hold.frames), recorder.hold.paused
			recorder.hold.mu.Unlock()
			if pending != 0 || !paused {
				t.Fatalf("holdback kept %d frames, paused=%v", pending, paused)
			}
			if err := recorder.Stop(time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, "captures", "origin", "seg-001.webm")); !os.IsNotExist(err) {
				t.Fatalf("held frame reached encoder: %v", err)
			}
		})
	}
}
func TestFrameCaptureEnablesNavigationBeforeInitialOriginRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	chrome := newFakeChrome()
	chrome.totalFrames = 0
	defer chrome.close()
	start := time.Now()
	artifacts, err := NewRecordingArtifacts(t.TempDir(), "startup_order", start)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
	if err != nil {
		t.Fatal(err)
	}
	source, err := StartFrameCapture(context.Background(), chrome.wsURL(), "http://fixture.test", recorder)
	if err != nil {
		t.Fatal(err)
	}
	chrome.mu.Lock()
	methods := append([]string(nil), chrome.methods...)
	chrome.mu.Unlock()
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	if err := recorder.Stop(time.Now()); err != nil {
		t.Fatal(err)
	}
	first := func(method string) int {
		for i, got := range methods {
			if got == method {
				return i
			}
		}
		return -1
	}
	if enable, origin := first("Page.enable"), first("Page.getFrameTree"); enable < 0 || origin <= enable {
		t.Fatalf("navigation subscription did not precede origin read: %v", methods)
	}
}

func TestFrameCaptureCloseDuringOriginReadIsClean(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	for _, mode := range []string{"close", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			chrome := newFakeChrome()
			chrome.totalFrames = 0
			defer chrome.close()
			start := time.Now()
			artifacts, err := NewRecordingArtifacts(t.TempDir(), mode, start)
			if err != nil {
				t.Fatal(err)
			}
			recorder, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			source, err := StartFrameCapture(ctx, chrome.wsURL(), "http://fixture.test", recorder)
			if err != nil {
				t.Fatal(err)
			}
			gate := make(chan struct{})
			started := make(chan struct{}, 1)
			chrome.mu.Lock()
			chrome.frameTreeGate = gate
			chrome.frameTreeStarted = started
			chrome.mu.Unlock()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				close(gate)
				_ = source.Close()
				t.Fatal("periodic origin read did not begin")
			}
			if mode == "cancel" {
				cancel()
			}
			closed := make(chan error, 1)
			go func() { closed <- source.Close() }()
			select {
			case err := <-closed:
				close(gate)
				if err != nil {
					t.Fatalf("clean shutdown reported an origin failure: %v", err)
				}
			case <-time.After(3 * time.Second):
				close(gate)
				t.Fatal("capture close waited on a canceled origin read")
			}
			if err := recorder.Stop(time.Now()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFrameCaptureCloseSkipsLateSignalFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	chrome := newFakeChrome()
	defer chrome.close()
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	chrome.evaluateValue = func(expr string) any {
		if expr != cobrowsepagesignals.Script {
			return 12.5
		}
		close(started)
		<-release
		return nil
	}
	cdp, err := dialCDPURL(chrome.wsURL(), nil, maxCDPMessageBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer cdp.Close()
	start := time.Now()
	artifacts, err := NewRecordingArtifacts(t.TempDir(), "late_signal", start)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	source := &FrameCapture{cdp: cdp, recorder: recorder, allowedOrigin: "http://fixture.test", cancel: func() {}, done: done}
	frameDone := make(chan struct{})
	go func() {
		defer close(frameDone)
		source.onVerifiedFrame(context.Background(), screencastFrame{jpeg: []byte{0xff, 0xd8, 0xff, 0xd9}}, make(chan error, 1))
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("frame signal check did not start")
	}
	if err := recorder.Pause("capture_stopped", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatalf("clean close reported a signal failure: %v", err)
	}
	if err := recorder.Resume(time.Now()); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case <-frameDone:
	case <-time.After(2 * time.Second):
		t.Fatal("detached signal check did not finish")
	}
	source.mu.Lock()
	sourceErr := source.err
	source.mu.Unlock()
	recorder.hold.mu.Lock()
	paused := recorder.hold.paused
	recorder.hold.mu.Unlock()
	if sourceErr != nil || paused {
		t.Fatalf("late signal failure changed closed capture or resumed recorder: error=%v paused=%v", sourceErr, paused)
	}
	if err := recorder.Stop(time.Now()); err != nil {
		t.Fatal(err)
	}
}
