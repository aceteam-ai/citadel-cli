package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserruntime"
	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

type browserReadinessCheck struct {
	name, status, detail string
	fatal                bool
}

type browserReadinessProbes struct {
	goos, arch string
	chromium   func() (string, error)
	lookPath   func(string) (string, error)
	readFile   func(string) ([]byte, error)
	run        doctorCommandRunner
	ffmpeg     func() (string, error)
	// runtimeImage is the release's pinned browser-runtime image, or empty.
	runtimeImage string
	// engine runs one container-engine command.
	engine func(ctx context.Context, args ...string) ([]byte, error)
}

func productionBrowserReadinessProbes() browserReadinessProbes {
	return browserReadinessProbes{runtime.GOOS, runtime.GOARCH, platform.FindChromium, exec.LookPath, os.ReadFile, func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).Output()
	}, platform.FindFFmpeg, browserruntime.PinnedImage, func(ctx context.Context, args ...string) ([]byte, error) {
		return catalog.SelectContainerRuntime().EngineCommandContext(ctx, args...).Output()
	}}
}

// These probes are read-only. In particular, doctor never starts a browser,
// display server, container, namespace, updater or service to test readiness.
func cobrowseReadiness(dir string, p browserReadinessProbes) []browserReadinessCheck {
	values, err := readApplianceConfig(dir)
	permissions, perr := config.LoadPermissionsStrict(dir)
	// The posture fails closed on a damaged permissions file, exactly as the
	// worker's live gate does, so a damaged file that still holds the marker
	// activates the checks here too (citadel-cli#1896).
	active := config.SetupPostureActive(dir) || (err == nil && values["browser_appliance"] == true)
	profile := browserReadinessCheck{name: "appliance profile", status: "INFO", detail: "not applied; browser checks are informational"}
	if err != nil {
		// A config.yaml read failure is fatal only when the posture marker is
		// present or the profile is applied; a node that never applied the
		// profile must not fail doctor over an unreadable config (citadel-cli#1896).
		profile.detail = err.Error()
		if active {
			profile.status, profile.fatal = "FAIL", true
		}
	} else if active {
		profile.status = "OK"
		profile.detail = "applied"
	}
	checks := []browserReadinessCheck{profile, {name: "host architecture", status: "INFO", detail: p.goos + "/" + p.arch}}
	addRequired := func(name, detail string, ok bool) {
		status := "OK"
		if !ok {
			status = "INFO"
			if active {
				status = "FAIL"
			}
		}
		checks = append(checks, browserReadinessCheck{name: name, status: status, detail: detail, fatal: active && !ok})
	}
	path, chromeErr := p.chromium()
	if chromeErr != nil || path == "" {
		addRequired("Chromium/Chrome", "not found; install Chromium or Chrome", false)
	} else {
		addRequired("Chromium/Chrome", path, true)
	}
	if p.goos == "linux" {
		path, xerr := p.lookPath("Xvfb")
		if xerr != nil || path == "" {
			addRequired("Xvfb", "not found; install Xvfb for the managed display", false)
		} else {
			addRequired("Xvfb", path, true)
		}
		status, detail, blocked := browserNamespaceReadiness(p.readFile)
		checks = append(checks, browserReadinessCheck{name: "unprivileged user namespaces", status: status, detail: detail, fatal: active && blocked})
		if active && blocked {
			checks[len(checks)-1].status = "FAIL"
		}
	} else {
		checks = append(checks, browserReadinessCheck{name: "Xvfb / user namespaces", status: "INFO", detail: "Linux-only readiness checks"})
	}
	checks = append(checks, browserFontReadiness(p)...)
	checks = append(checks, ffmpegReadiness(p)...)
	guardOK := perr == nil && permissions.CobrowsePublicOnly && (!active || permissions.SetupPosture == config.SetupPostureCobrowseOnly)
	guard := browserReadinessCheck{name: "public-only egress", status: "OK", detail: "on; private-address destinations refused"}
	if !guardOK {
		guard.status, guard.detail = "INFO", "off or unreadable; private-address protection is not verified"
		if active {
			guard.status, guard.fatal = "FAIL", true
			guard.detail = "appliance posture marker or public-only guard is missing; reapply the profile"
		}
	}
	checks = append(checks, guard)
	return checks
}

// ffmpegReadiness reports ffmpeg on the host and in the browser-runtime image.
// Only recording needs it, so a missing ffmpeg warns and never fails doctor. The
// image is judged by its label: doctor neither pulls nor starts it.
func ffmpegReadiness(p browserReadinessProbes) []browserReadinessCheck {
	host := browserReadinessCheck{name: "ffmpeg (host)", status: "OK"}
	path, err := p.ffmpeg()
	if err != nil || path == "" {
		host.status = "WARN"
		host.detail = "not found; browser recording is unavailable; " + platform.FFmpegInstallHint(p.goos)
	} else {
		host.detail = path
	}
	image := browserReadinessCheck{name: "ffmpeg (browser-runtime image)", status: "INFO"}
	if p.runtimeImage == "" {
		image.detail = "this release pins no browser-runtime image; sessions use the host browser"
		return []browserReadinessCheck{host, image}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := p.engine(ctx, "image", "inspect", "--format", `{{index .Config.Labels "`+browserruntime.ImageLabelFFmpeg+`"}}`, p.runtimeImage)
	switch {
	case err != nil:
		image.detail = "not verified; the image is not present or the container engine is unavailable"
	case strings.TrimSpace(string(out)) == "1":
		image.status, image.detail = "OK", "included in the image"
	default:
		image.status, image.detail = "WARN", "the image does not declare ffmpeg; update Citadel to get a newer image"
	}
	return []browserReadinessCheck{host, image}
}

func browserFontReadiness(p browserReadinessProbes) []browserReadinessCheck {
	var checks []browserReadinessCheck
	for _, font := range []struct{ name, query string }{{"fonts", ":"}, {"CJK fonts", ":lang=zh"}, {"emoji fonts", ":charset=1f600"}} {
		status, detail := "OK", "fontconfig reports coverage"
		binary, err := p.lookPath("fc-list")
		if err != nil || binary == "" {
			status, detail = "WARN", "fontconfig unavailable; coverage unknown"
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			data, err := p.run(ctx, binary, font.query, "family")
			cancel()
			if err != nil || strings.TrimSpace(string(data)) == "" {
				status, detail = "WARN", "font coverage missing or unverified; install suitable fonts"
			}
		}
		checks = append(checks, browserReadinessCheck{name: font.name, status: status, detail: detail})
	}
	return checks
}

func browserNamespaceReadiness(read func(string) ([]byte, error)) (status, detail string, blocked bool) {
	seen := false
	unknown, blockedBy := "", ""
	for _, path := range []string{"/proc/sys/user/max_user_namespaces", "/proc/sys/kernel/unprivileged_userns_clone"} {
		data, err := read(path)
		if err != nil {
			if !os.IsNotExist(err) {
				unknown = "namespace sysctl policy is unreadable; browser sandbox readiness is unknown"
			}
			continue
		}
		n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
		if err != nil {
			unknown = "namespace sysctl policy is malformed; browser sandbox readiness is unknown"
			continue
		}
		seen = true
		if n == 0 {
			blockedBy = path
		}
	}
	// An unknown gate must never hide an independently observed prohibition.
	// Read both gates before choosing a result, irrespective of their order.
	if blockedBy != "" {
		return "WARN", fmt.Sprintf("blocked by %s=0; Chromium's namespace sandbox cannot start", blockedBy), true
	}
	if unknown != "" {
		return "WARN", unknown, false
	}
	if data, err := read("/proc/sys/kernel/apparmor_restrict_unprivileged_userns"); err == nil {
		switch strings.TrimSpace(string(data)) {
		case "1":
			return "WARN", "AppArmor restricts unprivileged user namespaces; verify that the Chromium profile permits them", false
		case "0":
		default:
			return "WARN", "AppArmor namespace policy is unknown", false
		}
	} else if !os.IsNotExist(err) {
		return "WARN", "AppArmor namespace policy is unreadable", false
	}
	if !seen {
		return "WARN", "namespace sysctl policy could not be read; browser sandbox readiness is unknown", false
	}
	return "OK", "namespace sysctl gates are not blocked; browser sandbox execution was not tested", false
}
