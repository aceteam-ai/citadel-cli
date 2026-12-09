package update

import (
	"os"
	"path/filepath"
	"testing"
)

func newInstallFixtureHome(t *testing.T) {
	t.Helper()
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA"} {
		t.Setenv(key, t.TempDir())
	}
}

func TestInitializeAutoUpdateForNewInstallDefaultsOn(t *testing.T) {
	newInstallFixtureHome(t)
	if st, err := LoadState(); err != nil || st.AutoUpdate || st.AutoUpdateConfigured {
		t.Fatalf("fixture is not a fresh node: %+v %v", st, err)
	}
	wrote, err := InitializeAutoUpdateForNewInstall(true)
	if err != nil || !wrote {
		t.Fatalf("fresh install write = (%t, %v), want (true, nil)", wrote, err)
	}
	st, err := LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if !st.AutoUpdate || !st.AutoUpdateConfigured || st.Channel != "stable" {
		t.Fatalf("fresh install state = %+v, want auto-update on", st)
	}
}

func TestInitializeAutoUpdateForNewInstallOptOutPersists(t *testing.T) {
	newInstallFixtureHome(t)
	wrote, err := InitializeAutoUpdateForNewInstall(false)
	if err != nil || !wrote {
		t.Fatalf("opt-out write = (%t, %v), want (true, nil)", wrote, err)
	}
	for range 3 {
		wrote, err := InitializeAutoUpdateForNewInstall(true)
		if err != nil || wrote {
			t.Fatalf("rerun changed opt-out: (%t, %v)", wrote, err)
		}
		st, err := LoadState()
		if err != nil {
			t.Fatal(err)
		}
		if st.AutoUpdate || !st.AutoUpdateConfigured {
			t.Fatalf("opt-out not preserved: %+v", st)
		}
	}
}

func TestInitializeAutoUpdateForNewInstallNeverOverwritesExisting(t *testing.T) {
	for _, existing := range []string{
		`{"auto_update":false,"auto_update_configured":true,"channel":"stable"}`,
		`{"auto_update":true,"auto_update_configured":true,"channel":"stable"}`,
		`{"auto_update":false,"channel":"stable"}`,
		"{broken",
	} {
		t.Run(existing, func(t *testing.T) {
			newInstallFixtureHome(t)
			if err := EnsureUpdateDir(); err != nil {
				t.Fatal(err)
			}
			path := GetStateFilePath()
			if err := os.WriteFile(path, []byte(existing), 0600); err != nil {
				t.Fatal(err)
			}
			for _, enabled := range []bool{true, false} {
				wrote, err := InitializeAutoUpdateForNewInstall(enabled)
				if err != nil || wrote {
					t.Fatalf("existing state write = (%t, %v), want (false, nil)", wrote, err)
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != existing {
					t.Fatalf("existing state changed: %s %v", got, err)
				}
			}
		})
	}
}

func TestInitializeAutoUpdateForNewInstallRerunDoesNotChange(t *testing.T) {
	newInstallFixtureHome(t)
	if wrote, err := InitializeAutoUpdateForNewInstall(true); err != nil || !wrote {
		t.Fatalf("first run = (%t, %v)", wrote, err)
	}
	before, err := os.ReadFile(GetStateFilePath())
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if wrote, err := InitializeAutoUpdateForNewInstall(true); err != nil || wrote {
			t.Fatalf("rerun = (%t, %v), want no write", wrote, err)
		}
		after, err := os.ReadFile(GetStateFilePath())
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Fatalf("rerun changed state: %s != %s", after, before)
		}
	}
}

func TestInitializeAutoUpdateForNewInstallRejectsNonRegular(t *testing.T) {
	newInstallFixtureHome(t)
	path := GetStateFilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if wrote, err := InitializeAutoUpdateForNewInstall(true); err == nil || wrote {
		t.Fatalf("non-regular state = (%t, %v), want a refusal without a write", wrote, err)
	}
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		t.Fatalf("non-regular state was replaced: %v %v", info, err)
	}
}
