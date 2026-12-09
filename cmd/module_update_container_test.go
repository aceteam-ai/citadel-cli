package cmd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
)

// fakeModuleEngine puts a fake `docker` first on PATH. It knows one container,
// FAKE_CONTAINER (running unless FAKE_STOPPED is set), under the compose project
// "services", and logs every invocation to FAKE_LOG. No real engine is touched.
func fakeModuleEngine(t *testing.T, container string, running bool) (logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "$@" >> "$FAKE_LOG"
case "$1" in
info) exit 0 ;;
inspect)
  if [ "$4" = "$FAKE_CONTAINER" ] && [ -z "$FAKE_STOPPED" ]; then echo running; exit 0; fi
  exit 1 ;;
ps)
  case "$*" in
  *-aq*) exit 0 ;;
  *json*) printf '{"Names":"%s","Ports":"","Labels":"com.docker.compose.project=services"}\n' "$FAKE_CONTAINER" ;;
  *) echo "$FAKE_CONTAINER" ;;
  esac ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CITADEL_CONTAINER_RUNTIME", "docker")
	t.Setenv("FAKE_LOG", logPath)
	t.Setenv("FAKE_CONTAINER", container)
	if !running {
		t.Setenv("FAKE_STOPPED", "1")
	}
	return logPath
}

func composeUpCalls(t *testing.T, logPath string) int {
	t.Helper()
	data, _ := os.ReadFile(logPath)
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "compose ") && strings.Contains(line, " up -d") {
			n++
		}
	}
	return n
}

type moduleUpdateRig struct {
	servicesDir string
	entry       catalog.LockEntry
	src         catalog.Source
}

// newModuleUpdateRig installs module "voip" whose compose pins container_name
// (not citadel-voip) and stubs source resolution: the old commit resolves to the
// pinned-name compose, the new one to a compose with the same pin.
func newModuleUpdateRig(t *testing.T, pinned string, newHealth catalog.HealthCheck) moduleUpdateRig {
	t.Helper()
	configDir := writeManifestWithServices(t, []Service{
		{Name: "voip", Type: "docker", ComposeFile: filepath.Join("services", "voip.yml")},
	})
	servicesDir := filepath.Join(configDir, "services")
	compose := "services:\n  voip:\n    image: ghcr.io/x/voip:%d\n    container_name: " + pinned + "\n"
	if err := os.WriteFile(filepath.Join(servicesDir, "voip.yml"), []byte(fmt.Sprintf(compose, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()
	write := func(name string, v int) string {
		p := filepath.Join(cacheDir, name)
		if err := os.WriteFile(p, []byte(fmt.Sprintf(compose, v)), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldCompose, newCompose := write("old.yml", 1), write("new.yml", 2)

	prev := resolveModuleSourceFn
	resolveModuleSourceFn = func(src catalog.Source) (*catalog.ResolvedModule, error) {
		if src.Ref == "aaaaaaa1" { // rollback to the locked commit
			return &catalog.ResolvedModule{Manifest: &catalog.ServiceManifest{Name: "voip"}, ComposePath: oldCompose, Commit: "aaaaaaa1"}, nil
		}
		return &catalog.ResolvedModule{
			Manifest:    &catalog.ServiceManifest{Name: "voip", HealthCheck: newHealth},
			ComposePath: newCompose, Commit: "bbbbbbb2",
		}, nil
	}
	t.Cleanup(func() { resolveModuleSourceFn = prev })
	prevRestart := moduleUpdateRestart
	moduleUpdateRestart = true
	t.Cleanup(func() { moduleUpdateRestart = prevRestart })

	src, err := catalog.ParseSource("acme/voip")
	if err != nil {
		t.Fatal(err)
	}
	return moduleUpdateRig{
		servicesDir: servicesDir,
		entry:       catalog.LockEntry{Name: "voip", Source: "acme/voip", Commit: "aaaaaaa1"},
		src:         src,
	}
}

func TestModuleUpdate_PinnedContainerNameIsRestarted(t *testing.T) {
	logPath := fakeModuleEngine(t, "Voip-Main", true)
	rig := newModuleUpdateRig(t, "Voip-Main", catalog.HealthCheck{})

	if !updateOne(rig.entry, rig.src, rig.servicesDir) {
		t.Fatal("updateOne = false, want the update applied")
	}
	if n := composeUpCalls(t, logPath); n != 1 {
		data, _ := os.ReadFile(logPath)
		t.Fatalf("compose up calls = %d, want 1 (a running module with a pinned non-default name must be restarted)\n%s", n, data)
	}
}

func TestModuleUpdate_StoppedPinnedContainerIsNotStarted(t *testing.T) {
	logPath := fakeModuleEngine(t, "Voip-Main", false)
	rig := newModuleUpdateRig(t, "Voip-Main", catalog.HealthCheck{})

	if !updateOne(rig.entry, rig.src, rig.servicesDir) {
		t.Fatal("updateOne = false, want the update applied")
	}
	if n := composeUpCalls(t, logPath); n != 0 {
		t.Fatalf("compose up calls = %d, want 0 for a module that was not running", n)
	}
}

func TestModuleUpdate_PinnedContainerRollsBackOnFailedHealthCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer srv.Close()
	var port int
	if _, err := fmt.Sscanf(srv.Listener.Addr().String(), "127.0.0.1:%d", &port); err != nil {
		t.Fatal(err)
	}
	logPath := fakeModuleEngine(t, "Voip-Main", true)
	rig := newModuleUpdateRig(t, "Voip-Main", catalog.HealthCheck{Port: port, Endpoint: "/health"})

	if updateOne(rig.entry, rig.src, rig.servicesDir) {
		t.Fatal("updateOne = true, want the failed health check to roll the update back")
	}
	// One restart onto the new version, one onto the rolled-back version.
	if n := composeUpCalls(t, logPath); n != 2 {
		data, _ := os.ReadFile(logPath)
		t.Fatalf("compose up calls = %d, want 2 (restart, then rollback)\n%s", n, data)
	}
	got, err := os.ReadFile(filepath.Join(rig.servicesDir, "voip.yml"))
	if err != nil || !strings.Contains(string(got), "voip:1") {
		t.Fatalf("installed compose after rollback = %q, %v, want the previous version", got, err)
	}
}
