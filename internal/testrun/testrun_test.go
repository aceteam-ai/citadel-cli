//go:build !windows

package testrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/worklock"
)

func testCap(t *testing.T) Cap {
	t.Helper()
	return Cap{SlotDir: filepath.Join(t.TempDir(), "slots"), Slots: 1, Nice: 0, SlotWait: time.Second, Poll: 10 * time.Millisecond}
}

func shSpec(script string) Spec {
	return Spec{Argv: []string{"sh", "-c", script}, Timeout: 30 * time.Second}
}

func TestRunLocalReturnsRealExitCodeAndOutput(t *testing.T) {
	var out, errOut bytes.Buffer
	r, err := RunLocal(context.Background(), shSpec("echo hello; echo oops >&2; exit 3"), testCap(t), "node-a", &out, &errOut)
	if err != nil {
		t.Fatalf("RunLocal: %v", err)
	}
	if r.ExitCode != 3 || r.Signaled || r.TimedOut {
		t.Fatalf("receipt = %+v, want exit 3", r)
	}
	if out.String() != "hello\n" || errOut.String() != "oops\n" {
		t.Fatalf("output = %q / %q", out.String(), errOut.String())
	}
	if r.Placement != PlacementLocal || r.FallbackReason != FallbackNoRemotePlacement || r.Node != "node-a" {
		t.Fatalf("placement fields = %+v", r)
	}
}

func TestRunLocalExitCodeNotInferredFromText(t *testing.T) {
	r, err := RunLocal(context.Background(), shSpec("echo FAIL; echo exit status 1"), testCap(t), "n", &bytes.Buffer{}, &bytes.Buffer{})
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("receipt = %+v err = %v, want exit 0", r, err)
	}
}

func TestRunLocalReceiptCarriesNoCommandLine(t *testing.T) {
	secret := "token-sentinel-1785"
	spec := shSpec("true " + secret)
	r, err := RunLocal(context.Background(), spec, testCap(t), "n", &bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), secret) {
		t.Fatalf("receipt leaks argv: %s", b)
	}
	if r.CommandSHA256 != CommandDigest(spec.Argv) {
		t.Fatalf("digest mismatch")
	}
	if CommandDigest([]string{"ab", "c"}) == CommandDigest([]string{"a", "bc"}) {
		t.Fatal("digest does not bind element boundaries")
	}
}

func TestRunLocalTimeoutKillsProcessGroup(t *testing.T) {
	spec := Spec{Argv: []string{"sh", "-c", "sleep 30 & sleep 30; wait"}, Timeout: 300 * time.Millisecond}
	start := time.Now()
	r, err := RunLocal(context.Background(), spec, testCap(t), "n", &bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if !r.TimedOut || r.ExitCode == 0 {
		t.Fatalf("receipt = %+v, want timed out non-zero", r)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("timeout did not end the run promptly")
	}
}

func TestRunLocalAppliesNice(t *testing.T) {
	if _, err := exec.LookPath("nice"); err != nil {
		t.Skip("nice not on PATH")
	}
	c := testCap(t)
	c.Nice = 7
	var out bytes.Buffer
	// The inner sh forks after the group's priority was lowered.
	r, err := RunLocal(context.Background(), shSpec("sleep 0.2; nice"), c, "n", &out, &bytes.Buffer{})
	if err != nil || r.ExitCode != 0 {
		t.Fatalf("receipt = %+v err = %v", r, err)
	}
	if strings.TrimSpace(out.String()) != "7" || r.CapNice != 7 {
		t.Fatalf("niceness = %q, want 7", out.String())
	}
}

func TestRunLocalHonorsSlotLimit(t *testing.T) {
	c := testCap(t)
	c.SlotWait = 50 * time.Millisecond
	held, err := worklock.AcquireFile(filepath.Join(c.SlotDir, "slot-0.lock"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = RunLocal(context.Background(), shSpec("true"), c, "n", &bytes.Buffer{}, &bytes.Buffer{})
	if !errors.Is(err, ErrNoSlot) {
		t.Fatalf("err = %v, want ErrNoSlot", err)
	}
	held.Release()
	c.SlotWait = time.Second
	if r, err := RunLocal(context.Background(), shSpec("true"), c, "n", &bytes.Buffer{}, &bytes.Buffer{}); err != nil || r.ExitCode != 0 {
		t.Fatalf("after release: %+v %v", r, err)
	}
}

func TestRunLocalSecondSlotRunsConcurrently(t *testing.T) {
	c := testCap(t)
	c.Slots = 2
	held, err := worklock.AcquireFile(filepath.Join(c.SlotDir, "slot-0.lock"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	c.SlotWait = 0
	if r, err := RunLocal(context.Background(), shSpec("true"), c, "n", &bytes.Buffer{}, &bytes.Buffer{}); err != nil || r.ExitCode != 0 {
		t.Fatalf("second slot: %+v %v", r, err)
	}
}

func TestValidateRefuses(t *testing.T) {
	good := testCap(t)
	for _, s := range []Spec{{}, {Argv: []string{""}, Timeout: time.Second}, {Argv: []string{"true"}}, {Argv: []string{"true"}, Timeout: MaxTimeout + 1}} {
		if _, err := RunLocal(context.Background(), s, good, "n", nil, nil); err == nil {
			t.Fatalf("spec %+v accepted", s)
		}
	}
	for _, c := range []Cap{{SlotDir: "rel", Slots: 1}, {SlotDir: good.SlotDir}, {SlotDir: good.SlotDir, Slots: MaxSlots + 1}, {SlotDir: good.SlotDir, Slots: 1, Nice: 20}, {SlotDir: good.SlotDir, Slots: 1, SlotWait: -1}} {
		if _, err := RunLocal(context.Background(), shSpec("true"), c, "n", nil, nil); err == nil {
			t.Fatalf("cap %+v accepted", c)
		}
	}
}

func TestRunLocalStartFailureIsAnError(t *testing.T) {
	_, err := RunLocal(context.Background(), Spec{Argv: []string{"/nonexistent/testrun-binary"}, Timeout: time.Second}, testCap(t), "n", nil, nil)
	if err == nil {
		t.Fatal("missing binary reported as a run")
	}
}
