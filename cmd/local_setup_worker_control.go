// cmd/local_setup_worker_control.go
//
// Pause and Resume on the setup page's AceTeam card (citadel-cli#2137, first
// slice). Pause stops the per-user background worker and leaves sign-in
// autostart as it is, so the worker starts again at the next sign-in. Resume
// starts it again now without touching autostart. Unlike "Make available",
// Resume works on a later visit to the page: it needs no offer from this page
// session, but it still refuses unless this PC is registered and its
// co-browse-only posture (the setup marker and the public-only guard) still
// holds, and it drops this process's own network connection first, so one node
// key has one endpoint. The page sees only fixed copy.
package cmd

import (
	"context"
	"errors"
	"log"

	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
)

const (
	workerStepPause = "Pause the worker"

	workerUnknownCopy        = "Citadel can't tell whether this PC's background worker is running, so it changed nothing."
	workerNotRegisteredCopy  = "This PC is not connected to AceTeam, so there is no worker to pause or resume."
	workerResumeRefusedCopy  = "Resume needs this PC connected here with its safe settings still on."
	workerPauseOtherOSCopy   = "On Linux, stop the Citadel service instead. See Details."
	workerAlreadyPausedCopy  = "The background worker is already paused."
	workerAlreadyRunningCopy = "The background worker is already running."
	workerPauseOKCopy        = "Paused. AceTeam agents can't use this PC until you resume it or sign in again."
	workerPauseFailCopy      = "Citadel couldn't stop the background worker. Try again."
	workerResumeOKCopy       = "Resumed. AceTeam agents can use this PC again."
)

// pauseSetupWorker stops the background worker. It never changes autostart.
func pauseSetupWorker(d setupWorkerDeps) (localviewer.SetupActionResult, error) {
	if d.goos != "windows" && d.goos != "darwin" {
		return localviewer.SetupActionResult{OK: true, Message: workerPauseOtherOSCopy}, nil
	}
	if !d.registered() {
		return localviewer.SetupActionResult{}, errors.New(workerNotRegisteredCopy)
	}
	st := d.state()
	if st == nil {
		return localviewer.SetupActionResult{}, errors.New(workerUnknownCopy)
	}
	if !st.Running {
		return localviewer.SetupActionResult{OK: true, Message: workerAlreadyPausedCopy}, nil
	}
	if err := d.stop(); err != nil {
		log.Printf("[setup] worker: pause: %v", err)
		return localviewer.SetupActionResult{
			Steps:   []localviewer.SetupStep{{Name: workerStepPause, Status: stepFailed, Message: workerPauseFailCopy}},
			Message: workerPauseFailCopy,
		}, nil
	}
	return localviewer.SetupActionResult{
		OK:      true,
		Steps:   []localviewer.SetupStep{{Name: workerStepPause, Status: stepOK, Message: workerPauseOKCopy}},
		Message: workerPauseOKCopy,
	}, nil
}

// resumeSetupWorker starts the background worker again. It never changes
// autostart, and it refuses before any step unless the PC is registered, the
// posture holds and the worker's state is known.
func resumeSetupWorker(d setupWorkerDeps) (localviewer.SetupActionResult, error) {
	if d.goos != "windows" && d.goos != "darwin" {
		return localviewer.SetupActionResult{OK: true, Message: workerOtherOSCopy}, nil
	}
	if !d.registered() || !d.postureHolds() {
		return localviewer.SetupActionResult{}, errors.New(workerResumeRefusedCopy)
	}
	st := d.state()
	if st == nil {
		return localviewer.SetupActionResult{}, errors.New(workerUnknownCopy)
	}
	if st.Running {
		return localviewer.SetupActionResult{OK: true, Message: workerAlreadyRunningCopy}, nil
	}
	mac := d.goos == "darwin"
	pick := func(win, darwin string) string {
		if mac {
			return darwin
		}
		return win
	}
	res := localviewer.SetupActionResult{OK: true}
	if err := d.releaseNetwork(); err != nil {
		log.Printf("[setup] worker: resume: release the network connection: %v", err)
		res.OK = false
		res.Steps = append(res.Steps, localviewer.SetupStep{Name: workerStepHandOff, Status: stepFailed, Message: pick(workerHandOffFailCopy, workerMacHandOffFail)})
		res.Message = workerPartialCopy
		return res, nil
	}
	res.Steps = append(res.Steps, localviewer.SetupStep{Name: workerStepHandOff, Status: stepOK, Message: workerHandOffOKCopy})
	ctx, cancel := context.WithTimeout(context.Background(), workerStartTimeout)
	defer cancel()
	if err := d.start(ctx); err != nil {
		log.Printf("[setup] worker: resume: %v", err)
		res.OK = false
		res.Steps = append(res.Steps, localviewer.SetupStep{Name: workerStepStart, Status: stepFailed, Message: pick(workerStartFailCopy, workerMacStartFailCopy)})
		res.Message = workerPartialCopy
		return res, nil
	}
	res.Steps = append(res.Steps, localviewer.SetupStep{Name: workerStepStart, Status: stepOK, Message: workerResumeOKCopy})
	res.Message = workerResumeOKCopy
	return res, nil
}
