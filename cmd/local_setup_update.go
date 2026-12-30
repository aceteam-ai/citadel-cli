package cmd

import (
	"errors"
	"log"

	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
	"github.com/aceteam-ai/citadel-cli/internal/update"
)

const setupUpdateStep = "Keep up to date"

type setupUpdateDeps struct {
	state            func() (*update.State, error)
	workerState      func() (*update.State, error)
	capability       func() update.SelfUpdateCapability
	workerCapability func() update.SelfUpdateCapability
	enable           func() (bool, error)
	disable          func() error
	workerChooseOn   func() error
	workerChooseOff  func() error
	// chooseOn controls local checks. enable retains the worker's separate
	// update preference until the two switches can be unified.
	chooseOn func() error
}

func productionSetupUpdateDeps() *setupUpdateDeps {
	return &setupUpdateDeps{
		state: localUpdateStateForSetup, capability: localUpdateCapability,
		workerState:      update.LoadState,
		workerCapability: update.InspectSelfUpdateCapability,
		enable:           update.EnableAutoUpdateForSetup,
		disable:          func() error { return setLocalUpdateEnabled(false) },
		chooseOn:         func() error { return setLocalUpdateEnabled(true) },
		workerChooseOn:   func() error { return update.SetAutoUpdate(true) },
		workerChooseOff:  func() error { return update.SetAutoUpdate(false) },
	}
}

func (d *setupUpdateDeps) view() localviewer.SetupUpdateState {
	st, err := d.state()
	if err != nil {
		log.Printf("[setup] update preference read: %v", err)
		return localviewer.SetupUpdateState{Message: "Local update settings could not be read. Close Citadel, reopen it, and try again."}
	}
	message := "Signed update checks are off. Turn them on here to check once a day."
	if st.AutoUpdate {
		message = "Citadel checks for signed updates once a day while setup is open."
	}
	return localviewer.SetupUpdateState{Available: true, Enabled: st.AutoUpdate, Message: message, UpdateAvailable: st.AvailableUpdate}
}

func (d *setupUpdateDeps) workerView() localviewer.SetupUpdateState {
	st, err := d.workerState()
	if err != nil {
		log.Printf("[setup] worker update preference read: %v", err)
		return localviewer.SetupUpdateState{Message: "Worker update settings could not be read. Close Citadel, reopen it, and try again."}
	}
	available := d.workerCapability().State == update.SelfUpdateAvailable
	message := "Worker automatic updates are off."
	if st.AutoUpdate {
		message = "Worker automatic updates are on. A running worker installs signed updates when idle."
	}
	return localviewer.SetupUpdateState{Available: available, Enabled: st.AutoUpdate, Message: message}
}

func (d *setupUpdateDeps) start() localviewer.SetupStep {
	step := localviewer.SetupStep{Name: setupUpdateStep, Status: stepSkipped}
	capability := d.capability
	if d.workerCapability != nil {
		capability = d.workerCapability
	}
	if capability().State != update.SelfUpdateAvailable {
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
		step.Message = "Worker automatic updates remain off to preserve the saved worker setting."
		return step
	}
	step.Status, step.Message = stepOK, "Worker automatic updates are on."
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
		return localviewer.SetupActionResult{}, errors.New("Couldn't turn local update checks on. Close Citadel, open it again, and try once more.")
	}
	return localviewer.SetupActionResult{OK: true, Message: "Signed update checks are on."}, nil
}

func (d *setupUpdateDeps) turnOff() (localviewer.SetupActionResult, error) {
	if err := d.disable(); err != nil {
		log.Printf("[setup] disable automatic updates: %v", err)
		return localviewer.SetupActionResult{}, errors.New("Couldn't turn local update checks off. Close Citadel, open it again, and try once more.")
	}
	return localviewer.SetupActionResult{OK: true, Message: "Signed update checks are off."}, nil
}

func (d *setupUpdateDeps) turnWorkerOn() (localviewer.SetupActionResult, error) {
	if d.workerCapability().State != update.SelfUpdateAvailable {
		return localviewer.SetupActionResult{}, errors.New(updateIncapableCopy)
	}
	if err := d.workerChooseOn(); err != nil {
		log.Printf("[setup] enable worker updates: %v", err)
		return localviewer.SetupActionResult{}, errors.New("Couldn't turn worker automatic updates on. Close Citadel, open it again, and try once more.")
	}
	return localviewer.SetupActionResult{OK: true, Message: "Worker automatic updates are on."}, nil
}

func (d *setupUpdateDeps) turnWorkerOff() (localviewer.SetupActionResult, error) {
	if err := d.workerChooseOff(); err != nil {
		log.Printf("[setup] disable worker updates: %v", err)
		return localviewer.SetupActionResult{}, errors.New("Couldn't turn worker automatic updates off. Close Citadel, open it again, and try once more.")
	}
	return localviewer.SetupActionResult{OK: true, Message: "Worker automatic updates are off."}, nil
}
