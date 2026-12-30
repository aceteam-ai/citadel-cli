package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/machineclone"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func fakeMachine(t *testing.T, osID, hw string) {
	t.Helper()
	prev := currentMachineFn
	currentMachineFn = func() machineclone.Components {
		return machineclone.FromIdentifiers(platform.MachineIdentifiers{
			OSMachineID: osID, HardwareUUID: hw, MACs: []string{"52:54:00:12:34:56"},
		})
	}
	t.Cleanup(func() { currentMachineFn = prev })
}

func TestEnrollmentRecordsMachineFingerprint(t *testing.T) {
	prevFix := fixStatePermissionsFn
	fixStatePermissionsFn = func() {}
	t.Cleanup(func() { fixStatePermissionsFn = prevFix })
	fakeMachine(t, "os-a", "hw-a")
	dir := t.TempDir()

	if err := saveDeviceConfigToDir(dir, &nexus.TokenResponse{DeviceAPIToken: "tok"}); err != nil {
		t.Fatal(err)
	}
	rec, err := machineclone.Load(dir)
	if err != nil || rec == nil {
		t.Fatalf("enrollment did not record the machine: %v %v", rec, err)
	}
	if v := machineclone.Compare(rec, currentMachineFn()); v.State != machineclone.StateMatch {
		t.Fatalf("enrolled machine compares as %s", v.State)
	}
}

func TestWorkerMachineReport(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()

	// A node enrolled before the record existed is recorded on first start.
	fakeMachine(t, "os-a", "")
	r := workerMachineReport(dir, now)
	if r.Enrollment != machineclone.StateUnknown || r.CloneSuspected || r.InstanceID == "" {
		t.Fatalf("first start report = %+v", r)
	}
	if rec, _ := machineclone.Load(dir); rec == nil {
		t.Fatal("first start did not record the machine")
	}

	// A root worker on the same machine reads the hardware UUID too: still
	// a match, and the record gains it.
	fakeMachine(t, "os-a", "hw-a")
	if r := workerMachineReport(dir, now); r.Enrollment != machineclone.StateMatch {
		t.Fatalf("same machine report = %+v", r)
	}
	rec, _ := machineclone.Load(dir)
	if rec.Components.HardwareUUID == "" {
		t.Fatal("matching start did not backfill the hardware UUID")
	}

	// The disk restored onto other hardware: flagged, and the record is left
	// alone so the warning persists.
	fakeMachine(t, "os-a", "hw-b")
	r = workerMachineReport(dir, now)
	if !r.CloneSuspected || r.Enrollment != machineclone.StateMismatch {
		t.Fatalf("clone report = %+v", r)
	}
	if again, _ := machineclone.Load(dir); again.Components.HardwareUUID != rec.Components.HardwareUUID {
		t.Fatal("a mismatch rewrote the enrollment record")
	}
	if r2 := workerMachineReport(dir, now); !r2.CloneSuspected || r2.InstanceID != r.InstanceID {
		t.Fatalf("second check: %+v (instance id must be stable within a process)", r2)
	}
}

func TestCloneBannerOnlyOnMismatch(t *testing.T) {
	dir := t.TempDir()
	fakeMachine(t, "os-a", "hw-a")

	var buf bytes.Buffer
	printCloneBannerFor(&buf, dir)
	if buf.Len() != 0 {
		t.Fatalf("banner without a record: %q", buf.String())
	}
	if rec, err := machineclone.Load(dir); err != nil || rec != nil {
		t.Fatal("status must not record a fingerprint")
	}

	recordEnrollmentMachine(dir, time.Now())
	printCloneBannerFor(&buf, dir)
	if buf.Len() != 0 {
		t.Fatalf("banner on the enrolled machine: %q", buf.String())
	}

	fakeMachine(t, "os-a", "hw-b")
	printCloneBannerFor(&buf, dir)
	out := buf.String()
	for _, want := range []string{"CLONED NODE", "hardware UUID differs", cloneRemedy} {
		if !strings.Contains(out, want) {
			t.Fatalf("banner missing %q:\n%s", want, out)
		}
	}
}
