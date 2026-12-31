package cobrowsestream

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
)

func TestFrameCaptureRefusesRevokedDriverBeforeDial(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	start := time.Now()
	artifacts, err := NewRecordingArtifacts(t.TempDir(), "revoked", start)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
	if err != nil {
		t.Fatal(err)
	}
	ctx, revoke := context.WithCancel(context.Background())
	revoke()
	// A dial would return a connection error instead of the revoked lease error.
	source, err := StartFrameCapture(ctx, "ws://127.0.0.1:1/devtools/page/1", "http://fixture.test", recorder)
	if source != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("revoked capture = %v, %v", source, err)
	}
	if err := recorder.Stop(time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestFrameCaptureUsesDedicatedCDPAndHoldback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	requireVideoTools(t)
	for _, early := range []bool{true, false} {
		name := "finalized"
		if early {
			name = "paused_before_release"
		}
		t.Run(name, func(t *testing.T) {
			chrome := newFakeChrome()
			chrome.jpeg = fakeJPEG(t)
			chrome.totalFrames = 1
			defer chrome.close()
			root := t.TempDir()
			start := time.Now()
			artifacts, err := NewRecordingArtifacts(root, name, start)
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
					t.Fatal("verified CDP frame never reached recorder")
				case <-time.After(10 * time.Millisecond):
				}
			}
			if !early {
				time.Sleep(2200 * time.Millisecond)
			}
			if err := source.Close(); err != nil {
				t.Fatal(err)
			}
			if err := recorder.Stop(time.Now()); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "captures", name, "seg-001.webm")
			if early {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("pre-release frame reached encoder: %v", err)
				}
				return
			}
			probe := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name", "-of", "default=nw=1", path)
			output, err := probe.Output()
			if err != nil || !strings.Contains(string(output), "vp9") {
				t.Fatalf("dedicated CDP did not finalize VP9 segment: %s, %v", output, err)
			}
		})
	}
}

func TestFrameCaptureRefusesInvalidTarget(t *testing.T) {
	if _, err := StartFrameCapture(context.Background(), "", "", nil); err == nil {
		t.Fatal("accepted missing target and recorder")
	}
	for _, target := range []string{
		"ws://192.0.2.1:9222/devtools/page/1",
		"ws://localhost:9222/devtools/page/1",
		"wss://127.0.0.1:9222/devtools/page/1",
		"ws://user@127.0.0.1:9222/devtools/page/1",
		"ws://127.0.0.1:9222/devtools/page/1#fragment",
		"ws://127.0.0.1/devtools/page/1",
		"ws://127.0.0.1:65536/devtools/page/1",
		"ws://127.0.0.1:" + strconv.Itoa(cdppipe.HandleBase-1) + "/devtools/page/1",
		"ws://[2001:db8::1]:9222/devtools/page/1",
	} {
		if validCaptureTargetURL(target) {
			t.Errorf("accepted invalid target %q", target)
		}
	}
	for _, target := range []string{
		"ws://127.0.0.1:9222/devtools/page/1",
		"ws://[::1]:9222/devtools/page/1",
		"ws://127.0.0.1:" + strconv.Itoa(cdppipe.HandleBase) + "/devtools/page/1",
		"ws://[::1]:" + strconv.Itoa(cdppipe.HandleBase+1) + "/devtools/page/1",
	} {
		if !validCaptureTargetURL(target) {
			t.Errorf("refused loopback target %q", target)
		}
	}
}

func TestFrameCaptureCloseDropsDetachedFrames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	chrome := newFakeChrome()
	chrome.totalFrames = 0
	defer chrome.close()
	start := time.Now()
	artifacts, err := NewRecordingArtifacts(t.TempDir(), "detached", start)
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
	source.accept(screencastFrame{jpeg: fakeJPEG(t)}, make(chan error, 1))
	if err := recorder.Pause("handoff", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatalf("closing an already paused source: %v", err)
	}
	if err := recorder.Resume(time.Now()); err != nil {
		t.Fatal(err)
	}
	source.accept(screencastFrame{jpeg: fakeJPEG(t)}, make(chan error, 1))
	recorder.hold.mu.Lock()
	pending := len(recorder.hold.frames)
	recorder.hold.mu.Unlock()
	if pending != 0 {
		t.Fatal("detached source forwarded a frame after recorder resume")
	}
}

func TestFrameCaptureCloseReportsPauseFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	chrome := newFakeChrome()
	chrome.totalFrames = 0
	defer chrome.close()
	start := time.Now()
	artifacts, err := NewRecordingArtifacts(t.TempDir(), "pause_failure", start)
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
	if err := artifacts.timeline.Close(); err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err == nil {
		t.Fatal("close hid the recording pause failure")
	}
}

func TestFrameCaptureReportsBrowserDisconnect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	chrome := newFakeChrome()
	chrome.totalFrames = 0
	defer chrome.close()
	start := time.Now()
	artifacts, err := NewRecordingArtifacts(t.TempDir(), "disconnected", start)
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
	chrome.killConns()
	select {
	case <-source.done:
	case <-time.After(3 * time.Second):
		t.Fatal("browser disconnect did not stop capture")
	}
	if err := source.Close(); err == nil || !strings.Contains(err.Error(), "browser connection closed") {
		t.Fatalf("browser disconnect error was lost: %v", err)
	}
}

func TestFrameCaptureReportsPushFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	start := time.Now()
	artifacts, err := NewRecordingArtifacts(t.TempDir(), "push_failure", start)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
	if err != nil {
		t.Fatal(err)
	}
	source := &FrameCapture{recorder: recorder}
	failures := make(chan error, 1)
	source.accept(screencastFrame{}, failures)
	select {
	case err := <-failures:
		source.fail(err, "capture_error")
	case <-time.After(time.Second):
		t.Fatal("invalid frame did not report a push failure")
	}
	if source.err == nil || artifacts.state != recordingPaused {
		t.Fatalf("push failure was lost: %v, state %v", source.err, artifacts.state)
	}
}
