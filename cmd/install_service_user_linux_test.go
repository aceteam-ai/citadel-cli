//go:build linux

package cmd

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// installerSection returns the install.sh text from start up to end.
func installerSection(t *testing.T, start, end string) string {
	t.Helper()
	source, err := os.ReadFile("../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(string(source), start, 2)
	if len(parts) != 2 {
		t.Fatalf("installer marker %q missing", start)
	}
	body := strings.SplitN(parts[1], end, 2)
	if len(body) != 2 {
		t.Fatalf("installer marker %q missing", end)
	}
	return start + body[0]
}

// The installer may be started from a directory the service user cannot
// enter (a 0750 home); commands run as that user must start in its home.
func TestInstallerServiceUserCommandsRunFromServiceHome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can enter a mode 0 directory")
	}
	helper := installerSection(t, "as_service_user() {", "verify_service_account() {")
	root := t.TempDir()
	home := filepath.Join(root, "service-home")
	caller := filepath.Join(root, "caller")
	for _, dir := range []string{home, caller} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(caller, 0700) })
	// runuser and id are stubbed: the test exercises the helper's own
	// working-directory handling, not the privilege switch.
	script := strings.Join([]string{
		"set -e",
		`runuser() { shift 3; "$@"; }`,
		"id() { echo 4242; }",
		"SERVICE_USER=citadel",
		`SERVICE_HOME="` + home + `"`,
		helper,
		`cd "` + caller + `"`,
		`chmod 0 "` + caller + `"`,
		"as_service_user pwd",
	}, "\n")
	out, err := exec.Command("bash", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("as_service_user failed: %v: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != home {
		t.Fatalf("as_service_user ran in %q, want %q", got, home)
	}
}

func TestProvisionedUserCommandRunsFromOwnerHome(t *testing.T) {
	owner, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if got := runAsUser(owner.Username, "true").Dir; got != owner.HomeDir {
		t.Fatalf("provision command dir = %q, want %q", got, owner.HomeDir)
	}
}

// A worker that is not running after install must fail the installer and
// name the next command, not end with a success message.
func TestInstallerFailsWhenWorkerIsNotRunning(t *testing.T) {
	fn := installerSection(t, "start_worker() {", "# Summary")
	script := strings.Join([]string{
		`as_service_user() { [ "$*" = "systemctl --user start citadel-worker" ]; }`,
		"ok() { :; }",
		`err() { echo "ERR $1"; }`,
		`die() { err "$1"; exit 1; }`,
		"step() { :; }",
		"sleep() { :; }",
		"LOG_FILE=/dev/null",
		"SERVICE_USER=citadel",
		"SERVICE_NAME=citadel-worker",
		"INSTALL_DIR=/usr/local/bin",
		"BINARY_NAME=citadel",
		fn,
		"start_worker",
		"echo REACHED_SUCCESS",
	}, "\n")
	out, err := exec.Command("bash", "-c", script).CombinedOutput()
	if err == nil || strings.Contains(string(out), "REACHED_SUCCESS") {
		t.Fatalf("installer continued with a stopped worker: %s", out)
	}
	if !strings.Contains(string(out), "sudo -u citadel -i /usr/local/bin/citadel init") {
		t.Fatalf("installer did not name the init command: %s", out)
	}
}
