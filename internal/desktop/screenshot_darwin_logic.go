package desktop

// macOS screenshot through the system's own screencapture tool.
//
// Release builds are CGO_ENABLED=0, so a ScreenCaptureKit or CGDisplay backend
// is not reachable from Go here. screencapture ships with every macOS install,
// needs no extra dependency, and is subject to the same Screen Recording (TCC)
// permission a native backend would be. This file has no build tag so the
// argument and failure rules are tested on Linux; only the real exec runs on a
// Mac.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// macScreencapturePath is the absolute path of the system screencapture tool.
// It is never looked up on PATH, so a binary earlier on PATH cannot stand in
// for it.
const macScreencapturePath = "/usr/sbin/screencapture"

// ErrScreenRecordingDenied marks a capture refused because this process has no
// Screen Recording permission (or no display it may capture).
var ErrScreenRecordingDenied = errors.New("screen recording permission missing")

// macScreenRecordingHint is the operator instruction shared by readiness and
// capture failures.
const macScreenRecordingHint = "grant Screen Recording to the citadel binary in System Settings > " +
	"Privacy & Security > Screen Recording, then restart the worker"

// macCaptureRunner runs screencapture with args and returns its stderr.
type macCaptureRunner func(ctx context.Context, path string, args []string) (stderr string, err error)

// macScreencaptureArgs returns the screencapture arguments that write a silent
// (-x, no shutter sound) PNG of the main display to outPath.
func macScreencaptureArgs(outPath string) []string {
	return []string{"-x", "-t", "png", outPath}
}

// captureDarwin captures the main display as PNG. The image is written into a
// fresh owner-only temp directory and read back, so no other user can read or
// replace it in between, and the directory is always removed.
func captureDarwin(ctx context.Context, run macCaptureRunner) ([]byte, error) {
	dir, err := os.MkdirTemp("", "citadel-screenshot-")
	if err != nil {
		return nil, fmt.Errorf("screenshot temp dir: %w", err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("screenshot temp dir: %w", err)
	}
	out := filepath.Join(dir, "screen.png")

	captureCtx, cancel := context.WithTimeout(ctx, screenshotTimeout)
	defer cancel()
	stderr, runErr := run(captureCtx, macScreencapturePath, macScreencaptureArgs(out))

	data, readErr := os.ReadFile(out)
	if runErr == nil && readErr == nil && len(data) > 0 {
		return data, nil
	}
	return nil, classifyScreencaptureFailure(stderr, runErr)
}

// classifyScreencaptureFailure turns a failed screencapture run into an error
// an operator can act on. screencapture reports a missing Screen Recording
// permission as "could not create image from display", or exits cleanly
// without writing the file; both name the permission.
func classifyScreencaptureFailure(stderr string, runErr error) error {
	detail := strings.TrimSpace(stderr)
	lower := strings.ToLower(detail)
	if runErr == nil || strings.Contains(lower, "could not create image") {
		msg := "screencapture produced no image; this process may lack the Screen Recording permission, " +
			"or no user is signed in to the display: " + macScreenRecordingHint
		if detail != "" {
			msg += " (screencapture: " + detail + ")"
		}
		return fmt.Errorf("%w: %s", ErrScreenRecordingDenied, msg)
	}
	if errors.Is(runErr, context.DeadlineExceeded) {
		return fmt.Errorf("screencapture timed out after %s", screenshotTimeout)
	}
	if detail == "" {
		detail = runErr.Error()
	}
	return fmt.Errorf("screencapture failed: %s", detail)
}

// execMacCapture is the production macCaptureRunner.
func execMacCapture(ctx context.Context, path string, args []string) (string, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return stderr.String(), err
}

// diagnoseDarwinDesktop reports whether a screenshot can be attempted. It can
// only check that the system tool is present: without native calls the Screen
// Recording permission cannot be preflighted, so a refused capture is reported
// by the capture itself with ErrScreenRecordingDenied.
func diagnoseDarwinDesktop(stat func(string) (os.FileInfo, error)) error {
	fi, err := stat(macScreencapturePath)
	if err != nil || !fi.Mode().IsRegular() {
		return &VNCReadinessError{
			Reason: ReasonNoScreenTools,
			Detail: macScreencapturePath + " is missing; it ships with macOS and cannot be installed separately",
		}
	}
	return nil
}

// errMacInputUnavailable is returned for input actions on macOS until an input
// backend exists. It names the permission such a backend will need.
var errMacInputUnavailable = errors.New("input actions are not implemented on macOS yet " +
	"(they will need the Accessibility permission in System Settings > Privacy & Security > Accessibility)")
