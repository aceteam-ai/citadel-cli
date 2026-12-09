package lanerun

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Outbox file names. run.json is written last, so a directory without one is an
// interrupted run.
const (
	OutboxPatch         = "patch.diff"
	OutboxPatchSHA      = "patch.sha256"
	OutboxReport        = "REPORT.md"
	OutboxRunJSON       = "run.json"
	OutboxUnpublishable = "UNPUBLISHABLE"
	RunSchemaVersion    = 1
)

// RunRecord is run.json. It carries closed codes, counts, digests and
// repository-relative paths from the gate; it never carries a host name, a user
// name, a home path, a free-text error or any secret.
type RunRecord struct {
	SchemaVersion int           `json:"schema_version"`
	RunID         string        `json:"run_id"`
	Profile       string        `json:"profile"`
	ProfileDigest string        `json:"profile_digest"`
	Harness       string        `json:"harness"`
	Model         string        `json:"model"`
	BaseCommit    string        `json:"base_commit"`
	HostClass     string        `json:"host_class"`
	EgressLock    string        `json:"egress_lock"`
	StartedAt     string        `json:"started_at"`
	DurationMS    int64         `json:"duration_ms"`
	Outcome       Outcome       `json:"outcome"`
	OutcomeClass  Class         `json:"outcome_class"`
	Publishable   bool          `json:"publishable"`
	Exit          *Exit         `json:"exit,omitempty"`
	TimedOut      bool          `json:"timed_out,omitempty"`
	Progressing   *bool         `json:"progressing,omitempty"`
	ModelsSeen    []string      `json:"models_seen"`
	Patch         PatchRecord   `json:"patch"`
	ReportBytes   int           `json:"report_bytes"`
	Gate          []GateFinding `json:"gate"`
	CleanupFailed bool          `json:"cleanup_failed,omitempty"`
}

// Exit is how the harness process ended.
type Exit struct {
	Code     int  `json:"code"`
	Signaled bool `json:"signaled"`
}

// PatchRecord describes the patch file in the outbox.
type PatchRecord struct {
	SHA256  string `json:"sha256"`
	Bytes   int    `json:"bytes"`
	Files   int    `json:"files"`
	OverCap bool   `json:"over_cap,omitempty"`
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeOutbox writes one run's files and publishes them under dir with a single
// rename. The files are written into a fresh staging directory first, the
// UNPUBLISHABLE marker before anything else, and run.json last, so an
// interrupted write leaves either nothing under dir or a directory whose marker
// already says not to publish.
//
// The harness knows its run id and runs as the runner's user until #2207, so it
// can create dir first. The runner is the only legitimate creator of that name,
// so anything already there is removed and replaced. An outbox directory is
// still not an authority: a publisher takes the result the runner returned, or
// checks that run.json is present, says publishable, has no marker and matches
// the patch digest, and never trusts a directory it did not just receive.
//
// The patch and its digest are written even when the run is unpublishable, so an
// audit can read what was refused.
func writeOutbox(dir string, rec RunRecord, patch, report []byte, haveReport bool) error {
	stage, err := os.MkdirTemp(filepath.Dir(dir), ".stage-")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(stage)
		}
	}()
	write := func(name string, data []byte) error {
		f, err := os.OpenFile(filepath.Join(stage, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	if !rec.Publishable {
		if err := write(OutboxUnpublishable, []byte("not publishable: "+string(rec.Outcome)+"\n")); err != nil {
			return err
		}
	}
	if err := write(OutboxPatch, patch); err != nil {
		return err
	}
	if err := write(OutboxPatchSHA, []byte(rec.Patch.SHA256+"  "+OutboxPatch+"\n")); err != nil {
		return err
	}
	if haveReport {
		if err := write(OutboxReport, report); err != nil {
			return err
		}
	}
	buf, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return errors.New("run record does not marshal")
	}
	if err := write(OutboxRunJSON, append(buf, '\n')); err != nil {
		return err
	}
	if err := os.Rename(stage, dir); err != nil {
		if _, statErr := os.Lstat(dir); statErr != nil {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if err := os.Rename(stage, dir); err != nil {
			return err
		}
	}
	committed = true
	return nil
}

// nowUTC formats a time as RFC 3339 in UTC.
func nowUTC(t time.Time) string { return t.UTC().Format(time.RFC3339) }
