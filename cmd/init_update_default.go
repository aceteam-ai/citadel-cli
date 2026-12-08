package cmd

import (
	"os"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/update"
)

// Indirected so the init default can be proven without touching the test
// machine's real home or installed-binary layout.
var (
	initNewInstallAutoUpdateFn    = update.InitializeAutoUpdateForNewInstall
	initBinaryIsHomebrewManagedFn = update.CurrentBinaryIsHomebrewManaged
	initBinaryIsDesktopManagedFn  = update.CurrentBinaryIsDesktopManaged
)

// autoUpdateSetupOptOut reports whether this first install asked for automatic
// updates to stay off. It covers the shared --no-auto-update /
// CITADEL_NO_AUTO_UPDATE opt-out and the CITADEL_AUTO_UPDATE=false override.
func autoUpdateSetupOptOut() bool {
	if autoUpdateOptedOut() {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CITADEL_AUTO_UPDATE"))) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// applyInitAutoUpdateDefault records the one-time auto-update preference for a
// node that has no update state file yet (#1483). Existing files are never
// touched, so rerunning init preserves a saved choice. Homebrew and
// desktop-managed binaries keep their existing manual update paths.
func applyInitAutoUpdateDefault() {
	if initBinaryIsHomebrewManagedFn() || initBinaryIsDesktopManagedFn() {
		return
	}
	enabled := !autoUpdateSetupOptOut()
	if _, err := initNewInstallAutoUpdateFn(enabled); err != nil {
		Debug("auto-update default not saved: %v", err)
	}
}
