package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// citadel-cli#1912: local doctor names the control plane this PC belongs to.
func TestLocalDoctorShowsServer(t *testing.T) {
	base := serverTestDoctorDeps()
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

func serverTestDoctorDeps() localDoctorDeps {
	return localDoctorDeps{
		goos:     "linux",
		runner:   "headless",
		discover: func() (platform.BrowserInfo, error) { return platform.BrowserInfo{Path: "x", Kind: "chrome"}, nil },
		bindTest: func() error { return nil },
		vault:    func() (bool, error) { return false, nil },
		owner:    func() error { return nil },
		audit:    func() (localaudit.VerifyResult, error) { return localaudit.VerifyResult{}, nil },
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

func TestLocalDoctorServerHonorsPersistedPrivateCABinding(t *testing.T) {
	t.Setenv("CITADEL_SERVER", "")
	t.Setenv("CITADEL_AUTH_HOST", "")
	dir := t.TempDir()
	nexus := "https://nexus.tenant.test"
	auth := "https://web.tenant.test"
	pem := makePrivateCATestCA(t, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	digest := sha256.Sum256(pem)
	record, err := json.Marshal(map[string]any{
		"version": 1, "auth_origin": auth, "nexus_origin": nexus,
		"sha256": hex.EncodeToString(digest[:]), "pem": string(pem),
	})
	if err != nil {
		t.Fatal(err)
	}
	identityDir := filepath.Join(dir, "identity")
	if err := os.Mkdir(identityDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(identityDir, "control-ca.json")
	if err := os.WriteFile(path, record, 0600); err != nil {
		t.Fatal(err)
	}

	for _, cfg := range []*DeviceConfig{nil, {APIBaseURL: ""}} {
		got, saved, err := localDoctorServerWithState(cfg, dir, nexus)
		if err != nil || !saved || got != auth {
			t.Fatalf("persisted binding: got %q, saved %v, err %v", got, saved, err)
		}
	}
	selected := func() (string, bool, error) { return localDoctorServerWithState(nil, dir, nexus) }
	if _, _, err := setupServerForEnrollment(selected, defaultControlPlaneServer); !errors.Is(err, errSetupServerMismatch) {
		t.Fatalf("setup switched away from persisted binding: %v", err)
	}
	t.Setenv("CITADEL_SERVER", "https://other.example.test")
	if _, _, err := selected(); !errors.Is(err, errServerSwitch) {
		t.Fatalf("explicit server switched away from persisted binding: %v", err)
	}
	t.Setenv("CITADEL_SERVER", "")

	if err := os.WriteFile(path, []byte(`{"version":1,"auth_origin":"https://web.tenant.test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got, saved, err := selected(); err == nil || got != "" || saved {
		t.Fatalf("corrupt binding did not fail closed: got %q, saved %v, err %v", got, saved, err)
	}
	if _, _, err := setupServerForEnrollment(selected, defaultControlPlaneServer); err == nil {
		t.Fatal("setup ignored corrupt private CA binding")
	}
}

func TestSetupServerMatchesEnrollment(t *testing.T) {
	selected := func() (string, bool, error) { return "https://selected.example.test", false, nil }
	if got, saved, err := setupServerForEnrollment(selected, "https://selected.example.test"); err != nil || saved || got != "https://selected.example.test" {
		t.Fatalf("matching endpoint: got %q, saved %v, err %v", got, saved, err)
	}
	if got, _, err := setupServerForEnrollment(selected, "https://other.example.test"); got != "" || !errors.Is(err, errSetupServerMismatch) {
		t.Fatalf("mismatched endpoint must not be displayed: got %q, err %v", got, err)
	}
	if got, _, err := setupServerForEnrollment(func() (string, bool, error) { return "", false, errServerSwitch }, "https://other.example.test"); got != "" || !errors.Is(err, errServerSwitch) {
		t.Fatalf("invalid selection must not be displayed: got %q, err %v", got, err)
	}
}

func TestSetupServerLineDoesNotAdvertiseUnavailableSelector(t *testing.T) {
	d := serverTestDoctorDeps()
	d.setupPage = true
	d.server = func() (string, bool, error) { return "", false, errSetupServerMismatch }
	checks, _ := collectLocalDoctor(d)
	for _, c := range checks {
		if c.What == "Server" {
			if c.Display != "" || c.Status != "note" {
				t.Fatalf("mismatch should be a note with no server display: %+v", c)
			}
			return
		}
	}
	t.Fatal("missing setup Server note")
}

func TestSetupServerLineOmitsCLISelectorAdvice(t *testing.T) {
	d := serverTestDoctorDeps()
	d.setupPage = true
	d.server = func() (string, bool, error) { return "https://server.example.test", false, nil }
	checks, _ := collectLocalDoctor(d)
	for _, c := range checks {
		if c.What == "Server" {
			if strings.Contains(c.Display, "--server") || c.Display != "https://server.example.test (not enrolled yet)" {
				t.Fatalf("setup page advertised an unavailable selector: %+v", c)
			}
			return
		}
	}
	t.Fatal("missing setup Server line")
}

func TestSetupEnrollmentRefusesServerMismatchBeforeSideEffects(t *testing.T) {
	_, err := productionEnrollWithServer(context.Background(), enrollOptions{}, func() (string, bool, error) {
		return "", false, errSetupServerMismatch
	})
	if kind, ok := enrollFailureKind(err); !ok || kind != enrollMisconfigured {
		t.Fatalf("server mismatch should fail before enrollment starts: %v", err)
	}
}
