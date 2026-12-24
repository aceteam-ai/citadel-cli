// Package machineclone decides whether this machine is still the one that
// enrolled the node credential it carries (citadel-cli#2432).
//
// A VM restored from backup, or a disk copied to a second machine, keeps the
// node credential, the identity key and the hostname, so nothing else in
// Citadel can tell the two copies apart. At enrollment the node records a
// fingerprint of the machine (Record, saved next to the credential); every
// later check compares the live machine against it (Compare).
//
// Only salted hashes are stored or reported, never a raw identifier. The
// package reads no network state and resolves no directory: callers pass the
// node config dir.
package machineclone

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// FileName is the record's file name inside the node config dir.
const FileName = "machine-fingerprint.json"

const recordVersion = 1

// Components are the hashed identifiers of one machine.
type Components struct {
	OSMachineID  string   `json:"os_machine_id,omitempty"`
	HardwareUUID string   `json:"hardware_uuid,omitempty"`
	MACs         []string `json:"macs,omitempty"`
}

// Record is what enrollment saves.
type Record struct {
	Version    int        `json:"version"`
	RecordedAt time.Time  `json:"recorded_at"`
	Components Components `json:"components"`
}

// State is the outcome of Compare.
type State string

const (
	// StateMatch: at least one identifier was comparable and all agreed.
	StateMatch State = "match"
	// StateMismatch: this machine is not the one that enrolled.
	StateMismatch State = "mismatch"
	// StateUnknown: no record, or nothing both sides could read.
	StateUnknown State = "unknown"
)

// Verdict is Compare's answer. Reasons name which identifiers differed.
type Verdict struct {
	State   State
	Reasons []string
}

func hashID(kind, v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("citadel-machine-fingerprint-v1:" + kind + ":" + v))
	return hex.EncodeToString(sum[:])
}

// FromIdentifiers hashes raw identifiers into Components.
func FromIdentifiers(ids platform.MachineIdentifiers) Components {
	c := Components{
		OSMachineID:  hashID("os", ids.OSMachineID),
		HardwareUUID: hashID("hw", ids.HardwareUUID),
	}
	seen := map[string]bool{}
	for _, m := range ids.MACs {
		h := hashID("mac", m)
		if h != "" && !seen[h] {
			seen[h] = true
			c.MACs = append(c.MACs, h)
		}
	}
	sort.Strings(c.MACs)
	return c
}

// Current reads and hashes this machine's identifiers.
func Current() Components {
	return FromIdentifiers(platform.ReadMachineIdentifiers())
}

// Fingerprint is one digest over the components, for the heartbeat. Two
// copies whose fingerprints differ are different machines; equal fingerprints
// do not prove the opposite (a byte-for-byte clone on identical virtual
// hardware), which is why the heartbeat also carries a per-process instance id.
func (c Components) Fingerprint() string {
	if c.OSMachineID == "" && c.HardwareUUID == "" && len(c.MACs) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(c.OSMachineID + "|" + c.HardwareUUID + "|" + strings.Join(c.MACs, ",")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Compare decides whether cur is the machine that wrote rec.
//
// Only identifiers present on both sides count, because readability differs
// by privilege (a root worker reads the DMI UUID, a user shell does not). The
// hardware UUID or the OS machine id differing is a mismatch. The MAC
// addresses decide only when neither id is comparable, and then only when the
// two sets share no address, so adding or swapping one NIC is not a clone.
func Compare(rec *Record, cur Components) Verdict {
	if rec == nil {
		return Verdict{State: StateUnknown}
	}
	old := rec.Components
	var reasons []string
	compared := false
	if old.HardwareUUID != "" && cur.HardwareUUID != "" {
		compared = true
		if old.HardwareUUID != cur.HardwareUUID {
			reasons = append(reasons, "hardware UUID differs")
		}
	}
	if old.OSMachineID != "" && cur.OSMachineID != "" {
		compared = true
		if old.OSMachineID != cur.OSMachineID {
			reasons = append(reasons, "OS machine id differs")
		}
	}
	if !compared && len(old.MACs) > 0 && len(cur.MACs) > 0 {
		compared = true
		if !overlap(old.MACs, cur.MACs) {
			reasons = append(reasons, "no network adapter address in common")
		}
	}
	switch {
	case len(reasons) > 0:
		return Verdict{State: StateMismatch, Reasons: reasons}
	case compared:
		return Verdict{State: StateMatch}
	default:
		return Verdict{State: StateUnknown}
	}
}

func overlap(a, b []string) bool {
	set := make(map[string]bool, len(a))
	for _, v := range a {
		set[v] = true
	}
	for _, v := range b {
		if set[v] {
			return true
		}
	}
	return false
}

// Backfill returns rec's components with any identifier the record lacks
// taken from cur, and whether anything was added. It never replaces a
// recorded value, and callers use it only after Compare returned
// StateMatch: an enrollment by a user who could not read the hardware UUID
// gains it the first time a root worker confirms the same machine.
func Backfill(rec *Record, cur Components) (Components, bool) {
	if rec == nil {
		return cur, false
	}
	out := rec.Components
	changed := false
	if out.HardwareUUID == "" && cur.HardwareUUID != "" {
		out.HardwareUUID = cur.HardwareUUID
		changed = true
	}
	if out.OSMachineID == "" && cur.OSMachineID != "" {
		out.OSMachineID = cur.OSMachineID
		changed = true
	}
	if len(out.MACs) == 0 && len(cur.MACs) > 0 {
		out.MACs = cur.MACs
		changed = true
	}
	return out, changed
}

// Load reads the record from dir. A missing record is (nil, nil).
func Load(dir string) (*Record, error) {
	data, err := os.ReadFile(filepath.Join(dir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("parse %s: %w", FileName, err)
	}
	if rec.Version != recordVersion {
		return nil, fmt.Errorf("%s: unsupported version %d", FileName, rec.Version)
	}
	return &rec, nil
}

// Save writes a record of c into dir, replacing any earlier one atomically.
func Save(dir string, c Components, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(Record{Version: recordVersion, RecordedAt: now.UTC(), Components: c}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, FileName+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	// Readable by others: it holds only salted hashes, and a record written
	// by a root worker must stay readable by an operator's `citadel status`.
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, FileName))
}

// Report is the heartbeat's machine block.
type Report struct {
	// Fingerprint is Components.Fingerprint of the live machine.
	Fingerprint string `json:"fingerprint,omitempty"`
	// InstanceID is random per worker process. The backend seeing two
	// instance ids live at once for one node credential means two machines
	// are serving that node, whatever their fingerprints say.
	InstanceID string `json:"instance_id"`
	// Enrollment is "match", "mismatch" or "unknown" (see State).
	Enrollment State `json:"enrollment"`
	// CloneSuspected is Enrollment == mismatch.
	CloneSuspected bool `json:"clone_suspected,omitempty"`
	// Reasons names the identifiers that differed.
	Reasons []string `json:"reasons,omitempty"`
}

// NewInstanceID returns a random per-process id.
func NewInstanceID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// BuildReport assembles the heartbeat block.
func BuildReport(cur Components, v Verdict, instanceID string) *Report {
	return &Report{
		Fingerprint:    cur.Fingerprint(),
		InstanceID:     instanceID,
		Enrollment:     v.State,
		CloneSuspected: v.State == StateMismatch,
		Reasons:        v.Reasons,
	}
}
