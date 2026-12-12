//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStreamSettingsMissingIsEmptyDamagedIsRefused(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadStreamSettingsStrict(dir)
	if err != nil || len(s.AllowedPaths) != 0 {
		t.Fatalf("missing file: %+v %v", s, err)
	}
	for _, body := range []string{"allowed_paths: [/var/log/x\n", "allowed_paths: [relative]\n", "allowed_paths: [/a/../b]\n", "syslog_binds: [host.example]\n", "syslog_sources: [192.0.2.1]\n", "unknown: [\n"} {
		if err := os.WriteFile(filepath.Join(dir, streamSettingsFile), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadStreamSettingsStrict(dir); err == nil {
			t.Fatalf("accepted %q", body)
		}
	}
}

func TestStreamSettingsRoundTripOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	want := &StreamSettings{AllowedPaths: []string{"/var/log/synthetic/", "/var/log/auth.log"}, SyslogBinds: []string{"192.0.2.10"}, SyslogSources: []string{"192.0.2.0/24"}}
	if err := SaveStreamSettings(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadStreamSettingsStrict(dir)
	if err != nil || len(got.AllowedPaths) != 2 || got.SyslogBinds[0] != "192.0.2.10" || got.SyslogSources[0] != "192.0.2.0/24" {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	info, err := os.Stat(filepath.Join(dir, streamSettingsFile))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v %v", info.Mode(), err)
	}
	if err := SaveStreamSettings(dir, &StreamSettings{AllowedPaths: []string{"relative"}}); err == nil {
		t.Fatal("saved an invalid allowlist")
	}
}

func TestStreamsPermissionDefaultsOff(t *testing.T) {
	if DefaultPermissions().Streams {
		t.Fatal("Streams is on by default")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, permissionsFile), []byte("shell: true\nfiles: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPermissionsStrict(dir)
	if err != nil || p.Streams {
		t.Fatalf("an existing file enabled Streams: %+v %v", p, err)
	}
}
