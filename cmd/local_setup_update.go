package cmd

import (
	"errors"
	"log"

	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
	"github.com/aceteam-ai/citadel-cli/internal/update"
)

const setupUpdateStep = "Keep up to date"

type setupUpdateDeps struct {
	state      func() (*update.State, error)
	capability func() update.SelfUpdateCapability
	enable     func() (bool, error)
	disable    func() error
	// chooseOn saves "on" as the human's explicit choice; enable keeps an
	// earlier "off".
	chooseOn func() error
}

func productionSetupUpdateDeps() *setupUpdateDeps {
	return &setupUpdateDeps{
		state: update.LoadState, capability: update.InspectSelfUpdateCapability,
		enable:   update.EnableAutoUpdateForSetup,
		disable:  func() error { return update.SetAutoUpdate(false) },
		chooseOn: func() error { return update.SetAutoUpdate(true) },
	}
}

func (d *setupUpdateDeps) view() localviewer.SetupUpdateState {
	st, err := d.state()
	if err != nil {
		log.Printf("[setup] update preference read: %v", err)
		return localviewer.SetupUpdateState{Message: "Automatic update settings could not be read. Use citadel update status in a terminal."}
	}
	message := "Automatic updates are off. Use citadel update enable to turn them on."
	if st.AutoUpdate {
		message = "Automatic updates are enabled in your settings. The worker follows its update policy and installs signed releases when idle."
	}
	return localviewer.SetupUpdateState{Available: true, Enabled: st.AutoUpdate, Message: message}
}

func (d *setupUpdateDeps) start() localviewer.SetupStep {
	step := localviewer.SetupStep{Name: setupUpdateStep, Status: stepSkipped}
	if d.capability().State != update.SelfUpdateAvailable {
		step.Message = "Not enabled: this installation cannot update itself. Use its installer or package manager to keep Citadel up to date."
		return step
	}
	on, err := d.enable()
	if err != nil {
		log.Printf("[setup] update preference write: %v", err)
		step.Status, step.Message = stepFailed, "Could not save automatic update settings. Use citadel update status in a terminal."
		return step
	}
	if !on {
		step.Message = "Automatic updates remain off to preserve this installation's saved setting. Use citadel update enable to turn them on."
		return step
	}
	step.Status, step.Message = stepOK, "Automatic updates are on. You can turn them off below."
	return step
}

const updateIncapableCopy = "This copy can't update itself. Use its installer or package manager to keep Citadel up to date."

// turnOn is the human's explicit choice, so unlike start it replaces a saved
// "off". It refuses before writing when this copy cannot update itself.
func (d *setupUpdateDeps) turnOn() (localviewer.SetupActionResult, error) {
	if d.capability().State != update.SelfUpdateAvailable {
		return localviewer.SetupActionResult{}, errors.New(updateIncapableCopy)
	}
	if err := d.chooseOn(); err != nil {
		log.Printf("[setup] enable automatic updates: %v", err)
		return localviewer.SetupActionResult{}, errors.New("Couldn't turn automatic updates on. Close Citadel, open it again, and try once more.")
	}
	return localviewer.SetupActionResult{OK: true, Message: "Automatic updates are on."}, nil
}

func (d *setupUpdateDeps) turnOff() (localviewer.SetupActionResult, error) {
	if err := d.disable(); err != nil {
		log.Printf("[setup] disable automatic updates: %v", err)
		return localviewer.SetupActionResult{}, errors.New("Couldn't turn automatic updates off. Close Citadel, open it again, and try once more.")
	}
	return localviewer.SetupActionResult{OK: true, Message: "Automatic updates are off."}, nil
}
