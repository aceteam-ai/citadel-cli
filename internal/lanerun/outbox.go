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

// writeOutbox writes one run's files into dir (which must not exist yet). The
// patch and its digest are written even when the run is unpublishable, so an
// audit can read what was refused; only the marker and run.json say not to
// publish.
func writeOutbox(dir string, rec RunRecord, patch, report []byte, haveReport bool) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	write := func(name string, data []byte) error {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			return err
		}
		return f.Close()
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
	if !rec.Publishable {
		if err := write(OutboxUnpublishable, []byte("not publishable: "+string(rec.Outcome)+"\n")); err != nil {
			return err
		}
	}
	buf, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return errors.New("run record does not marshal")
	}
	return write(OutboxRunJSON, append(buf, '\n'))
}

// nowUTC formats a time as RFC 3339 in UTC.
func nowUTC(t time.Time) string { return t.UTC().Format(time.RFC3339) }
