package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Docker Desktop readiness on Windows (citadel-cli#1061).
//
// Three field-observed failures of `citadel init --provision` live here:
// the readiness wait gave up after 60s and returned success anyway, the
// freshly installed docker CLI was not on the provisioning process's PATH
// (Docker Desktop updates the machine PATH, which a running process never
// re-reads), and an engine in Windows-containers mode passed as ready.
// The helpers below are untagged so their logic is tested on every OS.

// DockerReadyTimeoutEnv overrides the overall Docker Desktop readiness
// budget, in seconds. A first start plus WSL2 engine initialization can
// take several minutes.
const DockerReadyTimeoutEnv = "CITADEL_DOCKER_READY_TIMEOUT_SECONDS"

const (
	defaultDockerReadyTimeout = 5 * time.Minute
	dockerReadyPollInterval   = 3 * time.Second
	dockerReadyProbeTimeout   = 20 * time.Second
	maxDockerReadyTimeout     = 24 * time.Hour
)

// errDockerWrongBackend marks a running engine that is not serving Linux
// containers. Waiting longer cannot fix it, so the wait stops at once.
var errDockerWrongBackend = errors.New("docker engine is not running Linux containers")

// resolveDockerReadyTimeout returns the overall readiness budget. A missing,
// malformed or non-positive value falls back to the default.
func resolveDockerReadyTimeout(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultDockerReadyTimeout
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > int(maxDockerReadyTimeout/time.Second) {
		return defaultDockerReadyTimeout
	}
	return time.Duration(n) * time.Second
}

// windowsDockerInstallDirs lists candidate Docker Desktop install roots in
// preference order: machine-wide installs under Program Files only. Elevated
// provisioning must not execute candidates from user-writable directories.
// getenv is injected so tests never read the real environment.
func windowsDockerInstallDirs(getenv func(string) string) []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(base string, parts ...string) {
		base = strings.TrimSpace(base)
		if len(base) < 3 || base[1] != ':' || base[2] != '\\' && base[2] != '/' {
			return
		}
		drive := base[0]
		if (drive < 'A' || drive > 'Z') && (drive < 'a' || drive > 'z') {
			return
		}
		base = strings.TrimRight(base, `\/`)
		base = strings.ReplaceAll(base, "/", `\`)
		d := strings.Join(append([]string{base}, parts...), `\`)
		key := strings.ToLower(d)
		if seen[key] {
			return
		}
		seen[key] = true
		dirs = append(dirs, d)
	}
	add(getenv("ProgramFiles"), "Docker", "Docker")
	add(getenv("ProgramW6432"), "Docker", "Docker")
	add(`C:\Program Files`, "Docker", "Docker")
	return dirs
}

// appendPathDir returns pathList with dir placed last, unless dir is
// already present (compared case-insensitively, as Windows does).
func appendPathDir(pathList, dir, sep string) string {
	if dir == "" {
		return pathList
	}
	for _, p := range strings.Split(pathList, sep) {
		if strings.EqualFold(strings.TrimRight(p, `\/`), strings.TrimRight(dir, `\/`)) {
			return pathList
		}
	}
	if pathList == "" {
		return dir
	}
	return pathList + sep + dir
}

// findWindowsDockerCLIDir returns the first candidate install's CLI
// directory that holds docker.exe, or "" when none does.
func findWindowsDockerCLIDir(getenv func(string) string, exists func(string) bool) string {
	for _, root := range windowsDockerInstallDirs(getenv) {
		bin := root + `\resources\bin`
		if exists(bin + `\docker.exe`) {
			return bin
		}
	}
	return ""
}

// findWindowsDockerDesktopExe returns the first candidate Docker Desktop
// executable that exists, or "" when none does.
func findWindowsDockerDesktopExe(getenv func(string) string, exists func(string) bool) string {
	for _, root := range windowsDockerInstallDirs(getenv) {
		exe := root + `\Docker Desktop.exe`
		if exists(exe) {
			return exe
		}
	}
	return ""
}

func regularFileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

// ensureWindowsDockerOnPath makes the docker CLI resolvable by this process
// and every child it starts, without asking the operator to restart a shell.
// It is a no-op when docker already resolves.
func ensureWindowsDockerOnPath() bool {
	if _, err := exec.LookPath("docker"); err == nil {
		return true
	}
	dir := findWindowsDockerCLIDir(os.Getenv, regularFileExists)
	if dir == "" {
		return false
	}
	_ = os.Setenv("PATH", appendPathDir(os.Getenv("PATH"), dir, string(filepath.ListSeparator)))
	_, err := exec.LookPath("docker")
	return err == nil
}

// classifyDockerInfo judges one `docker info --format {{.OSType}}` probe.
// A nil error with OSType "linux" is ready; another OSType is the wrong
// backend; any probe error is "not ready yet" carrying its diagnostic.
func classifyDockerInfo(output string, runErr error) error {
	out := strings.TrimSpace(output)
	if runErr != nil {
		if out == "" {
			return runErr
		}
		if i := strings.LastIndexByte(out, '\n'); i >= 0 {
			out = strings.TrimSpace(out[i+1:])
		}
		return fmt.Errorf("%w: %s", runErr, out)
	}
	if !strings.EqualFold(out, "linux") {
		return fmt.Errorf("%w (reported OSType %q); switch Docker Desktop to Linux containers", errDockerWrongBackend, out)
	}
	return nil
}

// probeDockerLinuxEngine runs one bounded readiness probe.
func probeDockerLinuxEngine(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, dockerReadyProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "info", "--format", "{{.OSType}}")
	cmd.WaitDelay = 100 * time.Millisecond
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		diagnostic := stderr.String()
		if diagnostic == "" {
			diagnostic = string(out)
		}
		return classifyDockerInfo(diagnostic, err)
	}
	return classifyDockerInfo(string(out), nil)
}

// waitForDockerReady polls probe until it succeeds, returns a wrong-backend
// error, or timeout elapses. On exhaustion it returns an error carrying the
// last probe diagnostic, never success.
func waitForDockerReady(ctx context.Context, probe func(context.Context) error, timeout, interval time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for {
		err := probe(ctx)
		if err == nil {
			return nil
		}
		if errors.Is(err, errDockerWrongBackend) {
			return err
		}
		last = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("docker engine not ready after %s: last probe: %v", timeout, last)
		case <-time.After(interval):
		}
	}
}
