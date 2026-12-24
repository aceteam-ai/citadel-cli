//go:build windows

package cirunner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"golang.org/x/sys/windows"
)

// The supervisor and its handoff socket live inside the dedicated distro.
type HandoffServer struct {
	Path      string
	GID       int
	AllowUIDs []int
	Handle    func(context.Context, Request) Response
	Log       func(string, ...any)
}

func (*HandoffServer) Serve(context.Context) error { return ErrUnsupportedPlatform }

func Call(ctx context.Context, path string, req Request) (Response, error) {
	return CallFromUID(ctx, path, 0, req)
}

func CallFromUID(ctx context.Context, path string, expectedUID int, req Request) (Response, error) {
	if path != WSLHandoffSocket || expectedUID != 0 {
		return Response{}, errors.New("WSL handoff requires the root-owned supervisor socket")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		return Response{}, errors.New("cannot locate the CI WSL2 installation")
	}
	if err := verifyWSLHandoffDistro(wslHandoffRunner{ctx: ctx}, filepath.Join(base, "Citadel", "CI", "wsl2")); err != nil {
		return Response{}, errors.New("cannot verify the CI WSL2 installation")
	}
	return callWSLRPC(ctx, runWSLProcess, req)
}

func verifyWSLHandoffDistro(r WSLRunner, dir string) error {
	list, err := r.Run("--list", "--verbose")
	if err != nil {
		return err
	}
	distros, err := WSLDistributions(list)
	if err != nil || distros[CIDistro] != "2" {
		return errors.New("CI WSL2 distro is unavailable")
	}
	if err := OwnsWSLDistro(r, dir); err != nil {
		return err
	}
	conf, err := r.Run("-d", CIDistro, "-u", "root", "--exec", "cat", "/etc/wsl.conf")
	if err != nil || !HardenedWSLConf(conf) {
		return errors.New("CI WSL2 distro is not hardened")
	}
	return nil
}

type wslHandoffRunner struct{ ctx context.Context }

func (r wslHandoffRunner) Run(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
	defer cancel()
	b, err := runWSLProcess(ctx, args, nil)
	return platform.DecodeWindowsOutput(b), err
}

func (wslHandoffRunner) AvailableDisk(string) (uint64, error) {
	return 0, ErrUnsupportedPlatform
}

type boundedWSLOutput struct {
	data     []byte
	overflow bool
}

func (b *boundedWSLOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := maxHandoffMessage + 1 - len(b.data)
	if remaining < n {
		b.overflow = true
		if remaining > 0 {
			b.data = append(b.data, p[:remaining]...)
		}
	} else {
		b.data = append(b.data, p...)
	}
	return n, nil // Drain excess output so the child cannot block on its pipe.
}

func runWSLProcess(ctx context.Context, args []string, input []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "wsl.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	cmd.Stdin = bytes.NewReader(input)
	var output boundedWSLOutput
	cmd.Stdout = &output
	cmd.Stderr = io.Discard // Never return process diagnostics that could contain request data.
	cmd.WaitDelay = time.Second
	job, err := platform.StartInKillOnCloseJob(cmd)
	if err != nil {
		return nil, errors.New("cannot start WSL handoff")
	}
	defer windows.CloseHandle(job)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = windows.TerminateJobObject(job, 1)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errors.New("WSL handoff process failed")
	}
	if output.overflow {
		return nil, errors.New("WSL handoff reply too large")
	}
	return output.data, nil
}
