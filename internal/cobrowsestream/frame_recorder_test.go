package cobrowsestream

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
	if err := r.Flush(start.Add(27 * time.Second)); err != nil {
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
}
