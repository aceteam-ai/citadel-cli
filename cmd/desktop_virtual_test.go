package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetDesktopVirtual(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("device_api_token: test\norg_id: example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{true, false} {
		if err := setDesktopVirtual(dir, enabled); err != nil {
			t.Fatal(err)
		}
		got := readDeviceConfigFromDirs([]string{dir})
		if got == nil || got.DesktopVirtual != enabled || got.DeviceAPIToken != "test" {
			t.Fatalf("saved config = %+v, want virtual %t with token preserved", got, enabled)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("config mode = %v, want 0600", info.Mode().Perm())
		}
	}
}
