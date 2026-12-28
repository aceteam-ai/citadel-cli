package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// citadel-cli#1912: local doctor names the control plane this PC belongs to.
func TestLocalDoctorShowsServer(t *testing.T) {
	base := localDoctorDeps{
		goos:     "linux",
		runner:   "headless",
		discover: func() (platform.BrowserInfo, error) { return platform.BrowserInfo{Path: "x", Kind: "chrome"}, nil },
		bindTest: func() error { return nil },
		vault:    func() (bool, error) { return false, nil },
		owner:    func() error { return nil },
		audit:    func() (localaudit.VerifyResult, error) { return localaudit.VerifyResult{}, nil },
	}
	cases := []struct {
		name   string
		server func() (string, bool, error)
		want   []string
	}{
		{"saved", func() (string, bool, error) { return "https://server.example.test", true, nil },
			[]string{"[ok  ] Server", "https://server.example.test (saved enrollment)"}},
		{"default", func() (string, bool, error) { return defaultControlPlaneServer, false, nil },
			[]string{"[ok  ] Server", defaultControlPlaneServer + " (not enrolled yet"}},
		{"switch", func() (string, bool, error) { return "", false, errServerSwitch },
			[]string{"[note] Server", "server differs from saved enrollment", "whoami"}},
	}
	for _, c := range cases {
		d := base
		d.server = c.server
		var out bytes.Buffer
		if err := runLocalDoctor(d, &out); err != nil {
			t.Fatalf("%s: a server line must never fail the doctor: %v\n%s", c.name, err, out.String())
		}
		for _, w := range c.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%s: missing %q:\n%s", c.name, w, out.String())
			}
		}
		checks, _ := collectLocalDoctor(d)
		for _, check := range checks {
			if check.What == "Server" {
				if c.name == "switch" && check.Display != "" {
					t.Errorf("switch error exposed a display value: %q", check.Display)
				}
				if c.name != "switch" && check.Display != check.Detail {
					t.Errorf("%s: setup display differs from the resolved server: %q", c.name, check.Display)
				}
				if got := setupCheck(check).Display; got != check.Display {
					t.Errorf("%s: setup display was lost: %q", c.name, got)
				}
			}
		}
	}

	var out bytes.Buffer
	if err := runLocalDoctor(base, &out); err != nil || strings.Contains(out.String(), "] Server") {
		t.Fatalf("no server dep means no line: %v\n%s", err, out.String())
	}
}

// rootServerSelection follows the same precedence as the other commands: the
// saved enrollment wins when nothing is named, and a different named server
// is refused rather than shown as if it applied.
func TestRootServerSelectionUsesSavedAndRefusesSwitch(t *testing.T) {
	t.Setenv("CITADEL_SERVER", "")
	t.Setenv("CITADEL_AUTH_HOST", "")
	if got, err := resolveServerSelection(rootServerSelection("server.example.test")); err != nil || got != "https://server.example.test" {
		t.Fatalf("saved: got %q, %v", got, err)
	}
	if got, err := resolveServerSelection(rootServerSelection("")); err != nil || got != defaultControlPlaneServer {
		t.Fatalf("default: got %q, %v", got, err)
	}
	t.Setenv("CITADEL_SERVER", "dev.example.test")
	if got, err := resolveServerSelection(rootServerSelection("")); err != nil || got != "https://dev.example.test" {
		t.Fatalf("env: got %q, %v", got, err)
	}
	if _, err := resolveServerSelection(rootServerSelection("server.example.test")); !errors.Is(err, errServerSwitch) {
		t.Fatalf("a different named server on an enrolled PC must refuse, got %v", err)
	}
}
