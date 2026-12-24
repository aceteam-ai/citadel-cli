package machineclone

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func comps(os, hw string, macs ...string) Components {
	return FromIdentifiers(platform.MachineIdentifiers{OSMachineID: os, HardwareUUID: hw, MACs: macs})
}

func rec(c Components) *Record { return &Record{Version: recordVersion, Components: c} }

func TestCompare(t *testing.T) {
	const mac = "52:54:00:12:34:56"
	enrolled := comps("os-a", "hw-a", mac)
	cases := []struct {
		name string
		rec  *Record
		cur  Components
		want State
	}{
		{"no record", nil, enrolled, StateUnknown},
		{"same machine", rec(enrolled), enrolled, StateMatch},
		// The reported incident: a disk restored onto another hypervisor
		// keeps the OS machine id and the MAC; only the firmware UUID moves.
		{"restored on new hardware, same MAC", rec(enrolled), comps("os-a", "hw-b", mac), StateMismatch},
		{"OS machine id differs", rec(enrolled), comps("os-b", "hw-a", mac), StateMismatch},
		// A user shell cannot read the DMI UUID; only the OS id is compared.
		{"unprivileged reader", rec(enrolled), comps("os-a", "", mac), StateMatch},
		{"nic swapped, ids equal", rec(enrolled), comps("os-a", "hw-a", "52:54:00:aa:bb:cc"), StateMatch},
		{"only MACs comparable, disjoint", rec(comps("", "", mac)), comps("", "", "52:54:00:aa:bb:cc"), StateMismatch},
		{"only MACs comparable, one shared", rec(comps("", "", mac, "52:54:00:00:00:01")), comps("", "", mac), StateMatch},
		{"nothing comparable", rec(comps("", "hw-a")), comps("os-a", ""), StateUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Compare(tc.rec, tc.cur)
			if v.State != tc.want {
				t.Fatalf("state = %s, want %s (reasons %v)", v.State, tc.want, v.Reasons)
			}
			if (v.State == StateMismatch) != (len(v.Reasons) > 0) {
				t.Fatalf("reasons %v inconsistent with %s", v.Reasons, v.State)
			}
		})
	}
}

func TestHashesNormalizeAndHideRawValues(t *testing.T) {
	a := comps("ABC", " HW-1 ", "52:54:00:12:34:56", "52:54:00:12:34:56")
	b := comps("abc", "hw-1", "52:54:00:12:34:56")
	if a.Fingerprint() != b.Fingerprint() {
		t.Fatal("case or whitespace changed the fingerprint")
	}
	if len(a.MACs) != 1 {
		t.Fatalf("duplicate MAC not removed: %v", a.MACs)
	}
	data, _ := json.Marshal(a)
	for _, raw := range []string{"abc", "hw-1", "52:54:00"} {
		if strings.Contains(strings.ToLower(string(data)), raw) {
			t.Fatalf("raw identifier %q in %s", raw, data)
		}
	}
	if (Components{}).Fingerprint() != "" {
		t.Fatal("empty components must have no fingerprint")
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if r, err := Load(dir); err != nil || r != nil {
		t.Fatalf("missing record: %v %v", r, err)
	}
	c := comps("os-a", "hw-a", "52:54:00:12:34:56")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := Save(dir, c, now); err != nil {
		t.Fatal(err)
	}
	r, err := Load(dir)
	if err != nil || r == nil {
		t.Fatalf("load: %v %v", r, err)
	}
	if !r.RecordedAt.Equal(now) || Compare(r, c).State != StateMatch {
		t.Fatalf("round trip lost data: %+v", r)
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatal("damaged record must be an error, not a missing one")
	}
}

func TestBackfillOnlyAddsMissing(t *testing.T) {
	r := rec(comps("os-a", ""))
	cur := comps("os-a", "hw-a", "52:54:00:12:34:56")
	got, changed := Backfill(r, cur)
	if !changed || got.HardwareUUID != cur.HardwareUUID || got.OSMachineID != r.Components.OSMachineID {
		t.Fatalf("backfill = %+v changed=%v", got, changed)
	}
	if _, changed := Backfill(rec(cur), comps("os-b", "hw-b")); changed {
		t.Fatal("backfill must never replace a recorded value")
	}
}

func TestBuildReport(t *testing.T) {
	c := comps("os-a", "hw-a")
	r := BuildReport(c, Verdict{State: StateMismatch, Reasons: []string{"hardware UUID differs"}}, "inst")
	if !r.CloneSuspected || r.Enrollment != StateMismatch || r.InstanceID != "inst" || r.Fingerprint != c.Fingerprint() {
		t.Fatalf("report = %+v", r)
	}
	if a, b := NewInstanceID(), NewInstanceID(); a == "" || a == b {
		t.Fatalf("instance ids %q %q", a, b)
	}
}
