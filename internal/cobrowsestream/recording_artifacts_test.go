package cobrowsestream

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRecordingArtifactsPrivateLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	root := t.TempDir()
	now := time.Unix(100, 0)
	r, err := NewRecordingArtifacts(root, "record_1", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(root, "captures"), filepath.Join(root, "captures", "record_1")} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
			t.Fatalf("recording directory permissions: %s: %v, %v", path, info, err)
		}
	}
	f, relative, err := r.BeginSegment()
	if err != nil || relative != filepath.Join("captures", "record_1", "seg-001.webm") {
		t.Fatalf("segment path = %q, %v", relative, err)
	}
	if err := r.Pause("handoff", now.Add(time.Second)); err == nil {
		t.Fatal("paused with an open segment")
	}
	if _, err := f.Write([]byte("synthetic webm bytes")); err != nil {
		t.Fatal(err)
	}
	if err := r.FinishSegment(false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(root, relative))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("segment permissions: %v, %v", info, err)
	}
	if err := r.Pause("handoff", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.BeginSegment(); err == nil {
		t.Fatal("began segment while paused")
	}
	if err := r.Resume(now.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	f, relative, err = r.BeginSegment()
	if err != nil || !strings.HasSuffix(relative, "seg-002.webm") {
		t.Fatalf("second segment = %q, %v", relative, err)
	}
	if err := r.FinishSegment(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, relative)); !os.IsNotExist(err) {
		t.Fatalf("discarded segment remains: %v", err)
	}
	if err := r.Stop(now.Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := r.Resume(now.Add(4 * time.Second)); err == nil {
		t.Fatal("resumed stopped recording")
	}
	timeline, err := os.ReadFile(filepath.Join(root, "captures", "record_1", "timeline.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(timeline), `"event":"pause","reason":"handoff"`) ||
		strings.Count(string(timeline), "\n") != 4 {
		t.Fatalf("timeline = %s", timeline)
	}
}

func TestRecordingArtifactsRefusesUnsafePathsAndEmptySegments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	root := t.TempDir()
	now := time.Unix(100, 0)
	for _, id := range []string{"", "..", "../escape", "a/b", strings.Repeat("a", 65)} {
		if _, err := NewRecordingArtifacts(root, id, now); err == nil {
			t.Fatalf("accepted recording id %q", id)
		}
	}
	captures := filepath.Join(root, "captures")
	if err := os.Symlink(t.TempDir(), captures); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRecordingArtifacts(root, "safe", now); err == nil {
		t.Fatal("accepted symlinked capture directory")
	}
	if err := os.Remove(captures); err != nil {
		t.Fatal(err)
	}
	r, err := NewRecordingArtifacts(root, "safe", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRecordingArtifacts(root, "safe", now); err == nil {
		t.Fatal("reused an existing recording")
	}
	_, relative, err := r.BeginSegment()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.FinishSegment(false); err == nil {
		t.Fatal("accepted an empty segment")
	}
	if _, err := os.Stat(filepath.Join(root, relative)); !os.IsNotExist(err) {
		t.Fatalf("empty segment remains: %v", err)
	}
	if err := r.Pause("bad reason with spaces", now.Add(time.Second)); err == nil {
		t.Fatal("accepted free-text pause reason")
	}
	if err := r.Stop(now.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestRecordingArtifactsTimelineFailureStopsRecording(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	now := time.Unix(100, 0)
	for _, test := range []struct {
		name       string
		transition func(*RecordingArtifacts) error
	}{
		{"pause", func(r *RecordingArtifacts) error { return r.Pause("handoff", now.Add(time.Second)) }},
		{"stop", func(r *RecordingArtifacts) error { return r.Stop(now.Add(time.Second)) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, err := NewRecordingArtifacts(t.TempDir(), "record_1", now)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.timeline.Close(); err != nil {
				t.Fatal(err)
			}
			if err := test.transition(r); err == nil {
				t.Fatal("timeline failure was accepted")
			}
			if _, _, err := r.BeginSegment(); err == nil {
				t.Fatal("segment began after a failed timeline transition")
			}
			if err := r.Resume(now.Add(2 * time.Second)); err == nil {
				t.Fatal("recording resumed after a failed timeline transition")
			}
		})
	}
}
