package cmd

import (
	"os"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/update"
)

func stubInitUpdateCapability(t *testing.T) {
	t.Helper()
	homebrew, desktop := initBinaryIsHomebrewManagedFn, initBinaryIsDesktopManagedFn
	initBinaryIsHomebrewManagedFn = func() bool { return false }
	initBinaryIsDesktopManagedFn = func() bool { return false }
	t.Cleanup(func() {
		initBinaryIsHomebrewManagedFn, initBinaryIsDesktopManagedFn = homebrew, desktop
	})
}

func TestApplyInitAutoUpdateDefault(t *testing.T) {
	cases := []struct {
		name        string
		autoUpdate  string
		noAutoEnv   string
		noAutoFlag  bool
		wantEnabled bool
	}{
		{name: "fresh install enables", wantEnabled: true},
		{name: "init flag opts out", noAutoFlag: true},
		{name: "no-auto-update env opts out", noAutoEnv: "1"},
		{name: "auto-update false opts out", autoUpdate: "false"},
		{name: "auto-update off opts out", autoUpdate: "off"},
		{name: "auto-update true enables", autoUpdate: "true", wantEnabled: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useCmdFixtureHome(t, t.TempDir())
			stubInitUpdateCapability(t)
			t.Setenv("CITADEL_AUTO_UPDATE", tc.autoUpdate)
			t.Setenv("CITADEL_NO_AUTO_UPDATE", tc.noAutoEnv)
			original := noAutoUpdate
			noAutoUpdate = tc.noAutoFlag
			t.Cleanup(func() { noAutoUpdate = original })

			applyInitAutoUpdateDefault()

			state, err := update.LoadState()
			if err != nil {
				t.Fatal(err)
			}
			if state.AutoUpdate != tc.wantEnabled {
				t.Fatalf("auto-update = %t, want %t", state.AutoUpdate, tc.wantEnabled)
			}
			if !state.AutoUpdateConfigured {
				t.Fatal("install default not recorded as configured")
			}
		})
	}
}

func TestApplyInitAutoUpdateDefaultPreservesExistingState(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(map[bool]string{false: "existing off", true: "existing on"}[existing], func(t *testing.T) {
			useCmdFixtureHome(t, t.TempDir())
			stubInitUpdateCapability(t)
			t.Setenv("CITADEL_AUTO_UPDATE", "")
			t.Setenv("CITADEL_NO_AUTO_UPDATE", "")
			original := noAutoUpdate
			noAutoUpdate = false
			t.Cleanup(func() { noAutoUpdate = original })

			if err := update.SetAutoUpdate(existing); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				applyInitAutoUpdateDefault()
				state, err := update.LoadState()
				if err != nil {
					t.Fatal(err)
				}
				if state.AutoUpdate != existing {
					t.Fatalf("rerun changed saved setting: %t, want %t", state.AutoUpdate, existing)
				}
			}
		})
	}
}

func TestApplyInitAutoUpdateDefaultSkipsManagedBinaries(t *testing.T) {
	cases := map[string]func(*testing.T){
		"homebrew": func(t *testing.T) {
			stubInitUpdateCapability(t)
			initBinaryIsHomebrewManagedFn = func() bool { return true }
		},
		"desktop": func(t *testing.T) {
			stubInitUpdateCapability(t)
			initBinaryIsDesktopManagedFn = func() bool { return true }
		},
	}
	for name, stub := range cases {
		t.Run(name, func(t *testing.T) {
			useCmdFixtureHome(t, t.TempDir())
			stub(t)
			t.Setenv("CITADEL_AUTO_UPDATE", "")
			t.Setenv("CITADEL_NO_AUTO_UPDATE", "")
			original := noAutoUpdate
			noAutoUpdate = false
			t.Cleanup(func() { noAutoUpdate = original })

			applyInitAutoUpdateDefault()

			if _, err := os.Lstat(update.GetStateFilePath()); !os.IsNotExist(err) {
				t.Fatalf("managed binary wrote update state: %v", err)
			}
		})
	}
}
