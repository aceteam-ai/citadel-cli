//go:build unix

package acpsession

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSanitizePathKeepsAbsoluteEntriesOnly(t *testing.T) {
	got := SanitizePath("/usr/bin::relative/bin:.:/bin:\x00/evil")
	if got != "/usr/bin:/bin" {
		t.Fatalf("PATH = %q", got)
	}
}

func TestIdentityValidate(t *testing.T) {
	home := t.TempDir()
	good := Identity{User: "u", Home: home, Path: "/usr/bin"}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		// Not owned by the invoking user: the root directory.
		if (Identity{User: "u", Home: "/", Path: "/usr/bin"}).Validate() == nil {
			t.Error("a home owned by another user was accepted")
		}
	}
	bad := map[string]Identity{
		"world-writable home": {User: "u", Home: open, Path: "/usr/bin"},
		"home is a file":      {User: "u", Home: file, Path: "/usr/bin"},
		"relative home":       {User: "u", Home: "rel", Path: "/usr/bin"},
		"unclean home":        {User: "u", Home: home + "/../" + filepath.Base(home), Path: "/usr/bin"},
		"newline in user":     {User: "u\nX=1", Home: home, Path: "/usr/bin"},
		"equals in user":      {User: "a=b", Home: home, Path: "/usr/bin"},
		"no path":             {User: "u", Home: home},
	}
	for name, id := range bad {
		if id.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
