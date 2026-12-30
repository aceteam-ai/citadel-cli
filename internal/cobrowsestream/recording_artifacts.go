package cobrowsestream

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"time"
)

var recordingIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var recordingReasonPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

type recordingState uint8

const (
	recordingActive recordingState = iota
	recordingPaused
	recordingStopped
)

// RecordingArtifacts owns one private recording directory and its lifecycle.
// Frame capture and encoding are separate: callers must finish an open segment
// before pausing or stopping, and must never publish these raw artifacts.
type RecordingArtifacts struct {
	mu       sync.Mutex
	dir      string
	relative string
	timeline *os.File
	segment  *os.File
	next     int
	state    recordingState
}

func privateDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("recording directory is not private")
	}
	return nil
}

// NewRecordingArtifacts creates captures/<id> under a trusted workspace root.
// The recording ID is opaque and path-safe; an existing recording is refused.
func NewRecordingArtifacts(root, id string, now time.Time) (*RecordingArtifacts, error) {
	if runtime.GOOS == "windows" {
		return nil, fmt.Errorf("private recording artifacts need Windows ACL support")
	}
	if root == "" || !recordingIDPattern.MatchString(id) || now.IsZero() {
		return nil, fmt.Errorf("invalid recording identity")
	}
	captures := filepath.Join(root, "captures")
	if err := privateDirectory(captures); err != nil {
		return nil, err
	}
	dir := filepath.Join(captures, id)
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, fmt.Errorf("create recording: %w", err)
	}
	timeline, err := os.OpenFile(filepath.Join(dir, "timeline.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, fmt.Errorf("create recording timeline: %w", err)
	}
	r := &RecordingArtifacts{dir: dir, relative: filepath.Join("captures", id), timeline: timeline}
	if err := r.event("start", "", now); err != nil {
		_ = timeline.Close()
		return nil, err
	}
	return r, nil
}

func (r *RecordingArtifacts) event(kind, reason string, now time.Time) error {
	entry, err := json.Marshal(struct {
		At     string `json:"at"`
		Event  string `json:"event"`
		Reason string `json:"reason,omitempty"`
	}{now.UTC().Format(time.RFC3339Nano), kind, reason})
	if err != nil {
		return err
	}
	entry = append(entry, '\n')
	if _, err := r.timeline.Write(entry); err != nil {
		return fmt.Errorf("write recording timeline: %w", err)
	}
	return r.timeline.Sync()
}

// BeginSegment creates the next owner-only output. The caller owns encoding,
// but FinishSegment must close the file before any lifecycle transition.
func (r *RecordingArtifacts) BeginSegment() (*os.File, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != recordingActive || r.segment != nil || r.next >= 999 {
		return nil, "", fmt.Errorf("recording cannot begin a segment")
	}
	name := fmt.Sprintf("seg-%03d.webm", r.next+1)
	f, err := os.OpenFile(filepath.Join(r.dir, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, "", fmt.Errorf("create segment: %w", err)
	}
	r.segment = f
	r.next++
	return f, filepath.Join(r.relative, name), nil
}

// FinishSegment keeps only a nonempty finalized file. The encoder must Close
// successfully before calling this; failed encodes use discard=true.
func (r *RecordingArtifacts) FinishSegment(discard bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.segment == nil {
		return fmt.Errorf("no open segment")
	}
	f := r.segment
	r.segment = nil
	var verifyErr error
	if !discard {
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Mode().Perm()&0077 != 0 {
			discard = true
			verifyErr = fmt.Errorf("segment is empty or not private")
		}
	}
	var err error
	if !discard {
		err = f.Sync()
	}
	err = errors.Join(verifyErr, err, f.Close())
	if discard || err != nil {
		err = errors.Join(err, os.Remove(f.Name()))
	}
	return err
}

func (r *RecordingArtifacts) transition(from, to recordingState, event, reason string, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state != from || r.segment != nil || now.IsZero() ||
		(reason != "" && !recordingReasonPattern.MatchString(reason)) {
		return fmt.Errorf("invalid recording transition")
	}
	if err := r.event(event, reason, now); err != nil {
		// A failed timeline cannot authorize more recording, even when the
		// requested transition was a pause or stop.
		r.state = recordingStopped
		return errors.Join(err, r.timeline.Close())
	}
	r.state = to
	if to == recordingStopped {
		return r.timeline.Close()
	}
	return nil
}

func (r *RecordingArtifacts) Pause(reason string, now time.Time) error {
	if reason == "" {
		return fmt.Errorf("pause reason is required")
	}
	return r.transition(recordingActive, recordingPaused, "pause", reason, now)
}

func (r *RecordingArtifacts) Resume(now time.Time) error {
	return r.transition(recordingPaused, recordingActive, "resume", "", now)
}

func (r *RecordingArtifacts) Stop(now time.Time) error {
	r.mu.Lock()
	state := r.state
	r.mu.Unlock()
	if state == recordingPaused {
		return r.transition(recordingPaused, recordingStopped, "stop", "", now)
	}
	return r.transition(recordingActive, recordingStopped, "stop", "", now)
}
