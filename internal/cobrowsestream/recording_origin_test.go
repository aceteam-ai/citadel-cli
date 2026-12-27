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
)

func TestRecordingOriginRequiresExactWebOrigin(t *testing.T) {
	for _, raw := range []string{"", "http://fixture.test/path", "https://fixture.test?x=1", "http://user@fixture.test", "file:///tmp/page", "https://fixture.test#x"} {
		if _, err := validateRecordingOrigin(raw); err == nil {
			t.Fatalf("accepted origin %q", raw)
		}
	}
	if got, err := validateRecordingOrigin("https://fixture.test:8443"); err != nil || got != "https://fixture.test:8443" {
		t.Fatalf("valid origin = %q, %v", got, err)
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
