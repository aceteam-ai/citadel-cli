package cobrowsestream

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFrameRecorderSplitsAtPauseAndDropsPending(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	requireVideoTools(t)
	root := t.TempDir()
	start := time.Unix(100, 0)
	artifacts, err := NewRecordingArtifacts(root, "split", start)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewFrameRecorder(context.Background(), artifacts, start, 10*time.Minute, maxRecordingBytes)
	if err != nil {
		t.Fatal(err)
	}
	jpeg := fakeJPEG(t)
	if err := r.Push(start, jpeg); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(start.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "captures", "split", "seg-001.webm")); !os.IsNotExist(err) {
		t.Fatalf("encoded before hold-back release: %v", err)
	}
	if err := r.Flush(start.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := r.Push(start.Add(27500*time.Millisecond), jpeg); err != nil {
		t.Fatal(err)
	}
	if err := r.Pause("handoff", start.Add(28*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := r.Push(start.Add(28500*time.Millisecond), jpeg); err == nil {
		t.Fatal("accepted a frame during handoff")
	}
	if err := r.Resume(start.Add(29 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := r.Push(start.Add(30*time.Second), jpeg); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(start.Add(32 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := r.Stop(start.Add(33 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"seg-001.webm", "seg-002.webm"} {
		path := filepath.Join(root, "captures", "split", name)
		info, err := os.Stat(path)
		if err != nil || info.Size() == 0 || info.Mode().Perm() != 0600 {
			t.Fatalf("bad private segment %s: %v, %v", name, info, err)
		}
		probe := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name", "-of", "default=nw=1", path)
		output, err := probe.Output()
		if err != nil || !strings.Contains(string(output), "vp9") {
			t.Fatalf("segment %s is not VP9 WebM: %s, %v", name, output, err)
		}
	}
}

func TestFrameRecorderRejectsBudgetsAndPausesOnInvalidFrame(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	root := t.TempDir()
	start := time.Unix(100, 0)
	artifacts, err := NewRecordingArtifacts(root, "bad_frame", start)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewFrameRecorder(context.Background(), artifacts, start, 16*time.Minute, maxRecordingBytes); err == nil {
		t.Fatal("accepted an overlong recording")
	}
	if _, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes+1); err == nil {
		t.Fatal("accepted an oversized recording")
	}
	r, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Push(start, []byte("pending")); err != nil {
		t.Fatal(err)
	}
	if err := r.Push(start.Add(time.Second), nil); err == nil {
		t.Fatal("accepted an empty frame")
	}
	if err := r.Resume(start.Add(61 * time.Second)); err == nil {
		t.Fatal("resumed beyond recording duration")
	}
	if err := r.Flush(start.Add(3 * time.Second)); err == nil {
		t.Fatal("released a frame after invalid capture")
	}
	if err := r.Stop(start.Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "captures", "bad_frame"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "timeline.jsonl" {
		t.Fatalf("invalid frame left artifacts: %v, %v", entries, err)
	}
	timeline, err := os.ReadFile(filepath.Join(root, "captures", "bad_frame", "timeline.jsonl"))
	if err != nil || !strings.Contains(string(timeline), `"at":"1970-01-01T00:01:41Z","event":"pause","reason":"invalid_frame"`) {
		t.Fatalf("invalid frame pause used the wrong capture time: %s, %v", timeline, err)
	}
}

func TestFrameRecorderTimeLimitPausesAndDropsPending(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	start := time.Unix(100, 0)
	artifacts, err := NewRecordingArtifacts(t.TempDir(), "time_limit", start)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Push(start.Add(59*time.Second), []byte("pending")); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(start.Add(61 * time.Second)); err == nil {
		t.Fatal("flushed after the recording time limit")
	}
	if artifacts.state != recordingPaused || !r.hold.paused || len(r.hold.frames) != 0 {
		t.Fatal("time limit left recording active or frames pending")
	}
}

func TestFrameRecorderByteLimitDiscardsSegment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	requireVideoTools(t)
	root := t.TempDir()
	start := time.Unix(100, 0)
	artifacts, err := NewRecordingArtifacts(root, "byte_limit", start)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Push(start, fakeJPEG(t)); err != nil {
		t.Fatal(err)
	}
	flushErr := r.Flush(start.Add(2 * time.Second))
	pauseErr := r.Pause("handoff", start.Add(3*time.Second))
	if flushErr == nil && pauseErr == nil {
		t.Fatal("recording accepted an encoded segment beyond its byte limit")
	}
	if artifacts.state != recordingPaused || r.written != 0 {
		t.Fatalf("byte limit did not pause recording: state %v, written %d", artifacts.state, r.written)
	}
	if _, err := os.Stat(filepath.Join(root, "captures", "byte_limit", "seg-001.webm")); !os.IsNotExist(err) {
		t.Fatalf("byte limit left a segment: %v", err)
	}
}

func TestFrameRecorderConcurrentLifecycleKeepsHoldbackClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	root := t.TempDir()
	start := time.Unix(100, 0)
	for i := range 32 {
		artifacts, err := NewRecordingArtifacts(root, fmt.Sprintf("race-%d", i), start)
		if err != nil {
			t.Fatal(err)
		}
		r, err := NewFrameRecorder(context.Background(), artifacts, start, time.Minute, maxRecordingBytes)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Pause("handoff", start.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		r.pausePending.Add(1)
		if err := r.Resume(start.Add(2 * time.Second)); err == nil {
			t.Fatal("resumed while a pause was pending")
		}
		r.pausePending.Add(-1)
		ready := make(chan struct{})
		var work sync.WaitGroup
		for _, action := range []func() error{
			func() error { return r.Resume(start.Add(2 * time.Second)) },
			func() error { return r.Pause("handoff", start.Add(3*time.Second)) },
			func() error { return r.Flush(start.Add(4 * time.Second)) },
			func() error { return r.Stop(start.Add(5 * time.Second)) },
		} {
			work.Add(1)
			go func() {
				defer work.Done()
				<-ready
				_ = action() // Lifecycle order determines which transitions are valid.
			}()
		}
		close(ready)
		done := make(chan struct{})
		go func() { work.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent lifecycle operations deadlocked")
		}
		r.mu.Lock()
		artifacts.mu.Lock()
		r.hold.mu.Lock()
		state, paused, pending := artifacts.state, r.hold.paused, len(r.hold.frames)
		r.hold.mu.Unlock()
		artifacts.mu.Unlock()
		r.mu.Unlock()
		if state != recordingStopped || !paused || pending != 0 || !r.hold.pauseRequested.Load() {
			t.Fatalf("round %d left state %v, hold paused %t, pending %d", i, state, paused, pending)
		}
		if err := r.Push(start.Add(6*time.Second), []byte("frame")); !errors.Is(err, errHoldbackPaused) {
			t.Fatalf("round %d accepted frame after stop: %v", i, err)
		}
	}
}
