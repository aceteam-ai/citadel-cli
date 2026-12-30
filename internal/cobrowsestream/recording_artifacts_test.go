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

func TestRecordingArtifactsPinsDirectoryAfterPathReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	root := t.TempDir()
	now := time.Unix(100, 0)
	r, err := NewRecordingArtifacts(root, "record_1", now)
	if err != nil {
		t.Fatal(err)
	}
	captures := filepath.Join(root, "captures")
	moved := filepath.Join(root, "moved-captures")
	if err := os.Rename(captures, moved); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, captures); err != nil {
		t.Fatal(err)
	}
	f, _, err := r.BeginSegment()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("synthetic frame")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(moved, "record_1", "seg-001.webm")); err != nil {
		t.Fatalf("segment was not created in pinned directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "record_1", "seg-001.webm")); !os.IsNotExist(err) {
		t.Fatalf("segment reached replacement directory: %v", err)
	}
	if err := r.FinishSegment(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "record_1", "seg-001.webm")); !os.IsNotExist(err) {
		t.Fatalf("segment reached replacement directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(moved, "record_1", "seg-001.webm")); !os.IsNotExist(err) {
		t.Fatalf("discarded segment remains in pinned directory: %v", err)
	}
	if err := r.Stop(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(moved, "record_1", "timeline.jsonl")); err != nil {
		t.Fatalf("pinned timeline missing: %v", err)
	}
}

func TestRecordingArtifactsConcurrentStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL support is a later recorder gate")
	}
	for i := 0; i < 32; i++ {
		r, err := NewRecordingArtifacts(t.TempDir(), "record_1", time.Unix(100, 0))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Pause("handoff", time.Unix(101, 0)); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		stopDone := make(chan error, 1)
		resumeDone := make(chan error, 1)
		go func() {
			<-start
			stopDone <- r.Stop(time.Unix(103, 0))
		}()
		go func() {
			<-start
			resumeDone <- r.Resume(time.Unix(102, 0))
		}()
		close(start)
		if err := <-stopDone; err != nil {
			t.Fatalf("stop failed during resume: %v", err)
		}
		<-resumeDone // A resume after Stop may be refused.
		if _, _, err := r.BeginSegment(); err == nil {
			t.Fatal("segment began after concurrent stop")
		}
	}
}
