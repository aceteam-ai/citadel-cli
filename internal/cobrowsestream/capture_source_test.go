package cobrowsestream

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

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
}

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
	// There is no browser at this target. A dial would return a connection error
	// instead of the revoked lease error.
	source, err := StartFrameCapture(ctx, "ws://127.0.0.1:1/devtools/page/1", "http://fixture.test", recorder)
	if source != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("revoked capture = %v, %v", source, err)
	}
	if err := recorder.Stop(time.Now()); err != nil {
		t.Fatal(err)
	}
}
