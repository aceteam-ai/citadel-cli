package cmd

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/machineclone"
	"github.com/aceteam-ai/citadel-cli/internal/network"
)

// Clone detection (citadel-cli#2432). Enrollment records a fingerprint of the
// machine beside the node credential; the worker compares the live machine
// against it at start, reports the verdict plus a per-process instance id on
// every heartbeat, and `citadel status` prints a banner on a mismatch. The
// backend half (seeing two live instance ids for one credential and refusing
// jobs to one copy) is not in this repo.

// currentMachineFn reads the live machine's hashed identifiers; tests swap it.
var currentMachineFn = machineclone.Current

// cloneRemedy is the operator's way out on a copy that should not keep the
// identity. Logout clears the copied mesh key as well as the device
// credential, which a fresh enrollment alone would leave shared.
const cloneRemedy = "citadel logout && citadel init"

// recordEnrollmentMachine saves the enrolling machine's fingerprint into the
// node config dir. A new enrollment always replaces the earlier record: the
// machine enrolling now is, by definition, the one that owns the credential.
// Best-effort: a failure leaves the worker to record it on first start.
func recordEnrollmentMachine(dir string, now time.Time) {
	if err := machineclone.Save(dir, currentMachineFn(), now); err != nil {
		Debug("machine fingerprint not recorded: %v", err)
	}
}

var (
	workerInstanceOnce sync.Once
	workerInstanceID   string
)

// currentWorkerInstanceID is random per worker process and stable for its
// lifetime, so the backend can tell two concurrently running copies apart
// even when their hardware looks identical.
func currentWorkerInstanceID() string {
	workerInstanceOnce.Do(func() { workerInstanceID = machineclone.NewInstanceID() })
	return workerInstanceID
}

// workerMachineReport builds the heartbeat's machine block for a worker
// starting against dir. A node enrolled before #2432 has no record; it is
// recorded now (trust on first use), since nothing better is known. A
// matching record gains identifiers it lacked. A mismatch is reported and
// never rewritten, so the warning persists until the operator re-enrolls.
func workerMachineReport(dir string, now time.Time) *machineclone.Report {
	cur := currentMachineFn()
	rec, err := machineclone.Load(dir)
	if err != nil {
		Debug("machine fingerprint unreadable: %v", err)
		return machineclone.BuildReport(cur, machineclone.Verdict{State: machineclone.StateUnknown}, currentWorkerInstanceID())
	}
	if rec == nil {
		if err := machineclone.Save(dir, cur, now); err != nil {
			Debug("machine fingerprint not recorded: %v", err)
		}
		return machineclone.BuildReport(cur, machineclone.Verdict{State: machineclone.StateUnknown}, currentWorkerInstanceID())
	}
	v := machineclone.Compare(rec, cur)
	if v.State == machineclone.StateMatch {
		if filled, changed := machineclone.Backfill(rec, cur); changed {
			if err := machineclone.Save(dir, filled, rec.RecordedAt); err != nil {
				Debug("machine fingerprint not updated: %v", err)
			}
		}
	}
	return machineclone.BuildReport(cur, v, currentWorkerInstanceID())
}

var (
	startupMachineOnce   sync.Once
	startupMachineResult *machineclone.Report
)

// startupMachineReport is workerMachineReport for the worker's own node
// config dir, computed once per process (both heartbeat publishers share it)
// and printing the clone warning to stderr the first time.
func startupMachineReport() *machineclone.Report {
	startupMachineOnce.Do(func() {
		r := workerMachineReport(network.GetNodeConfigDir(), time.Now())
		if r.CloneSuspected {
			for _, line := range cloneWarningLines(r.Reasons) {
				fmt.Fprintln(os.Stderr, line)
			}
		}
		startupMachineResult = r
	})
	return startupMachineResult
}

// cloneWarningLines is the operator-facing text for a mismatch.
func cloneWarningLines(reasons []string) []string {
	why := "this machine does not match the one that enrolled"
	if len(reasons) > 0 {
		why += " (" + strings.Join(reasons, "; ") + ")"
	}
	return []string{
		"⚠️  CLONED NODE: " + why + ".",
		"   This copy carries another machine's node credential, so two machines may be serving one node.",
		"   To give this copy its own identity, run: " + cloneRemedy,
		"   Or stop this copy's worker (citadel service stop, or citadel worker stop for a per-user worker).",
	}
}

// printCloneBanner is the `citadel status` banner. It only reads: it never
// records a fingerprint, so running status on an unrecorded node changes
// nothing.
func printCloneBanner(w io.Writer) {
	printCloneBannerFor(w, network.GetNodeConfigDir())
}

func printCloneBannerFor(w io.Writer, dir string) {
	rec, err := machineclone.Load(dir)
	if err != nil || rec == nil {
		return
	}
	v := machineclone.Compare(rec, currentMachineFn())
	if v.State != machineclone.StateMismatch {
		return
	}
	lines := cloneWarningLines(v.Reasons)
	badColor.Fprintln(w, lines[0])
	for _, l := range lines[1:] {
		fmt.Fprintln(w, l)
	}
	fmt.Fprintln(w)
}
