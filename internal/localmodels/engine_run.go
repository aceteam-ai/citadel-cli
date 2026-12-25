package localmodels

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// WindowsEngineRunArgs fixes the local server's network and tool posture.
// The key lives in an owner-only file so it does not appear in process args.
// The alias is the served model id: without it llama-server reports the full
// file path, which carries the user's folder names into every model list.
func WindowsEngineRunArgs(model, alias, keyFile string, port int) ([]string, error) {
	if model == "" || keyFile == "" || port < 1 || port > 65535 || !ValidModelAlias(alias) {
		return nil, fmt.Errorf("invalid local engine launch settings")
	}
	return []string{
		"--model", model,
		"--alias", alias,
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--api-key-file", keyFile,
		"--cors-origins", "localhost",
		"--no-cors-credentials",
		"--no-webui",
		"--no-agent",
		"--no-ui-mcp-proxy",
		"--ctx-size", "32768",
	}, nil
}

// RunWindowsEngine runs a verified installed binary in the foreground. The
// command's context owns its lifetime, including interruption by the user.
func RunWindowsEngine(ctx context.Context, server, model, alias, keyFile string, port int,
	output io.Writer, ready func() error) error {
	args, err := WindowsEngineRunArgs(model, alias, keyFile, port)
	if err != nil {
		return err
	}
	return runEngineCommand(ctx, windowsEngineCommand(ctx, server, args...), port, windowsEngineReadyTimeout, output, ready)
}

// windowsEngineReadyTimeout bounds how long llama-server may take to load.
const windowsEngineReadyTimeout = 2 * time.Minute

// runEngineCommand starts command, waits up to readyTimeout for /health on the
// loopback port, calls ready, and then waits for the process to end.
func runEngineCommand(ctx context.Context, command *exec.Cmd, port int, readyTimeout time.Duration,
	output io.Writer, ready func() error) error {
	command.Stdout = output
	command.Stderr = output
	if err := command.Start(); err != nil {
		return fmt.Errorf("start local engine: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	if readyErr, exited := waitForWindowsEngine(ctx, port, done, readyTimeout); readyErr != nil {
		if !exited {
			_ = command.Process.Kill()
			<-done
		}
		return readyErr
	}
	if ready != nil {
		if err := ready(); err != nil {
			_ = command.Process.Kill()
			<-done
			return err
		}
	}
	if err := <-done; err != nil && ctx.Err() == nil {
		return fmt.Errorf("local engine stopped: %w", err)
	}
	return nil
}

// windowsEngineCommand keeps backend discovery in the verified binary tree.
// llama.cpp scans its current directory for backend DLLs before serving.
// Vulkan loader variables can redirect driver and layer discovery outside it.
func windowsEngineCommand(ctx context.Context, server string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, server, args...)
	command.Dir = filepath.Dir(server)
	command.Env = make([]string, 0, len(os.Environ()))
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "LLAMA_") || strings.HasPrefix(upper, "GGML_") || strings.HasPrefix(upper, "VK_") {
			continue
		}
		command.Env = append(command.Env, item)
	}
	return command
}

func waitForWindowsEngine(ctx context.Context, port int, done <-chan error, timeout time.Duration) (error, bool) {
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()
	endpoint := "http://127.0.0.1:" + strconv.Itoa(port) + "/health"
	for {
		select {
		case err := <-done:
			return fmt.Errorf("local engine exited before readiness: %v", err), true
		case <-deadline.Done():
			return fmt.Errorf("local engine did not become ready: %w", deadline.Err()), false
		default:
		}
		request, err := http.NewRequestWithContext(deadline, http.MethodGet, endpoint, nil)
		if err != nil {
			return err, false
		}
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				// A different listener can win the port between selection and
				// launch. Give a bind failure time to exit before advertising it.
				settle := time.NewTimer(500 * time.Millisecond)
				select {
				case err := <-done:
					settle.Stop()
					return fmt.Errorf("local engine exited before readiness: %v", err), true
				case <-deadline.Done():
					settle.Stop()
					return fmt.Errorf("local engine did not become ready: %w", deadline.Err()), false
				case <-settle.C:
				}
				return nil, false
			}
		}
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-timer.C:
		case err := <-done:
			timer.Stop()
			return fmt.Errorf("local engine exited before readiness: %v", err), true
		case <-deadline.Done():
			timer.Stop()
			return fmt.Errorf("local engine did not become ready: %w", deadline.Err()), false
		}
	}
}
