// cmd/local_setup_state.go
//
// The structured, read-only state behind the setup page (citadel-cli#2140 S2):
// each doctor line's id, tone and reason code, this PC's saved registration and
// its background worker. The page decides from these, never from the doctor's
// prose. Nothing here changes anything.
package cmd

import (
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
)

// Autostart states, as localviewer.SetupWorker documents them.
const (
	autostartOn        = "on"
	autostartOff       = "off"
	autostartDisabled  = "disabled_by_user"
	autostartElsewhere = "elsewhere"
	autostartUnknown   = "unknown"
)

// Reason codes of doctor lines. An autostart state other than "on" is
// reasonAutostartPrefix plus the state.
const (
	reasonAutostartPrefix = "autostart_"
	reasonPolicyBlocked   = "policy_blocked"
	reasonUploadsOff      = "uploads_off"
	reasonWorkerOff       = "worker_off"
	reasonWorkerLogLarge  = "worker_log_large"
)

// setupAutostart classifies the sign-in entry.
func setupAutostart(uw userWorkerState) string {
	switch {
	case uw.AutostartErr != nil:
		return autostartUnknown
	case !uw.Autostart.Set:
		return autostartOff
	case uw.Autostart.DisabledByUser:
		return autostartDisabled
	case !uw.Autostart.PointsAtThis:
		return autostartElsewhere
	default:
		return autostartOn
	}
}

// workerCheckReason is the reason code of one of the doctor's worker lines.
func workerCheckReason(what string, uw userWorkerState) string {
	switch what {
	case "Autostart":
		if st := setupAutostart(uw); st != autostartOn {
			return reasonAutostartPrefix + st
		}
	case "Worker":
		if !uw.Running {
			return reasonWorkerOff
		}
	case "Worker log":
		return reasonWorkerLogLarge
	}
	return ""
}

// setupCheck adds the page's id and tone to a doctor line.
func setupCheck(c localDoctorCheck) localviewer.SetupCheck {
	return localviewer.SetupCheck{
		Status: c.Status, What: c.What, Detail: c.Detail, Display: c.Display, Reason: c.Reason,
		ID:   strings.ReplaceAll(strings.ToLower(c.What), " ", "_"),
		Tone: checkTone(c.Status, c.Reason),
	}
}

func checkTone(status, reason string) string {
	if status == "FAIL" {
		return "problem"
	}
	switch reason {
	case reasonAutostartPrefix + autostartOff, reasonWorkerOff, reasonUploadsOff:
		return "off"
	case reasonAutostartPrefix + autostartDisabled, reasonAutostartPrefix + autostartElsewhere, reasonWorkerLogLarge:
		return "attention"
	}
	if status == "note" {
		return "note"
	}
	return "ok"
}

// productionSetupConnection reads the registration saved on this PC.
func productionSetupConnection() localviewer.SetupConnection {
	if !hasNodeRegistration() {
		return localviewer.SetupConnection{}
	}
	node, org := setupAlreadyInfo(nodeConfigDirFn())
	return localviewer.SetupConnection{Registered: true, NodeName: node, OrgName: org}
}

// productionSetupWorkerState reads the per-user worker. It is nil on Linux and
// on a Windows PC whose node folder is not this user's (an administrator's
// service runs the worker there), so the page never calls such a PC unavailable.
func productionSetupWorkerState(goos, exe string) *localviewer.SetupWorker {
	dir := ""
	switch goos {
	case "windows":
		var err error
		if dir, err = userWorkerNodeDir(); err != nil {
			return nil
		}
	case "darwin": // launchd is asked, not a folder
	default:
		return nil
	}
	return setupWorkerView(goos, readUserWorkerState(exe, dir))
}

// setupWorkerView is nil when launchd could not be read, because Running is
// then not known. On Windows the supervisor lock answers that separately from
// the sign-in entry.
func setupWorkerView(goos string, uw userWorkerState) *localviewer.SetupWorker {
	if goos == "darwin" && uw.AutostartErr != nil {
		return nil
	}
	return &localviewer.SetupWorker{Running: uw.Running, Autostart: setupAutostart(uw)}
}
