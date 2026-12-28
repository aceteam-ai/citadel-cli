package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBrowserPermissionUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name, yaml       string
		browser, desktop bool
	}{
		{"legacy denied", "desktop: false\n", false, false},
		{"legacy allowed", "desktop: true\n", true, true},
		{"legacy setup posture", "desktop: false\nsetup_posture: cobrowse_only\n", true, false},
		{"legacy appliance posture", "desktop: false\nsetup_posture: appliance\n", true, false},
		{"explicit setup posture denial", "browser: false\ndesktop: false\nsetup_posture: cobrowse_only\n", false, false},
		{"browser only", "browser: true\ndesktop: false\n", true, false},
		{"desktop only", "browser: false\ndesktop: true\n", false, true},
		{"fresh", "{}\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, permissionsFile), []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			strict, err := LoadPermissionsStrict(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range []*Permissions{strict, LoadPermissions(dir)} {
				if p.Browser != tc.browser || p.Desktop != tc.desktop {
					t.Fatalf("policy = %+v", p)
				}
				if err := SavePermissions(dir, p); err != nil {
					t.Fatal(err)
				}
				// Explicit Browser survives later Desktop changes.
				p.Desktop = !p.Desktop
				if err := SavePermissions(dir, p); err != nil {
					t.Fatal(err)
				}
				if LoadPermissions(dir).Browser != tc.browser {
					t.Fatal("Browser followed Desktop after save")
				}
			}
		})
	}
}
