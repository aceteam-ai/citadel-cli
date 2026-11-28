package update

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetupAutoUpdatePreference(t *testing.T) {
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA"} {
		t.Setenv(key, t.TempDir())
	}
	if st, err := LoadState(); err != nil || st.AutoUpdate || st.AutoUpdateConfigured {
		t.Fatalf("default changed: %+v %v", st, err)
	}
	if on, err := EnableAutoUpdateForSetup(); err != nil || !on {
		t.Fatalf("initial setup: %t %v", on, err)
	}
	if err := SetAutoUpdate(false); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if on, err := EnableAutoUpdateForSetup(); err != nil || on {
			t.Fatalf("setup replaced explicit off: %t %v", on, err)
		}
		if st, err := LoadState(); err != nil || st.AutoUpdate || !st.AutoUpdateConfigured {
			t.Fatalf("off not persisted: %+v %v", st, err)
		}
	}
	if err := SetAutoUpdate(true); err != nil {
		t.Fatal(err)
	}
	if on, err := EnableAutoUpdateForSetup(); err != nil || !on {
		t.Fatalf("explicit enable not retained: %t %v", on, err)
	}
}

func TestSetupAutoUpdateRefusesCorruptState(t *testing.T) {
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA"} {
		t.Setenv(key, t.TempDir())
	}
	path := GetStateFilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const bad = "{broken"
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnableAutoUpdateForSetup(); err == nil {
		t.Fatal("setup repaired corrupt preference implicitly")
	}
	if data, _ := os.ReadFile(path); string(data) != bad {
		t.Fatal("corrupt preference changed")
	}
}
