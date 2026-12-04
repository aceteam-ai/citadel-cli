package localmodels

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// WindowsEngineRunArgs fixes the local server's network and tool posture.
// The key lives in an owner-only file so it does not appear in process args.
func WindowsEngineRunArgs(model, keyFile string, port int) ([]string, error) {
	if model == "" || keyFile == "" || port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid local engine launch settings")
	}
	return []string{
		"--model", model,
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
func RunWindowsEngine(ctx context.Context, server, model, keyFile string, port int,
	output io.Writer) error {
	args, err := WindowsEngineRunArgs(model, keyFile, port)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, server, args...)
	command.Stdout = output
	command.Stderr = output
	command.Env = make([]string, 0, len(os.Environ()))
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(strings.ToUpper(key), "LLAMA_") {
			continue
		}
		command.Env = append(command.Env, item)
	}
	if err := command.Start(); err != nil {
		return fmt.Errorf("start local engine: %w", err)
	}
	if err := command.Wait(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("local engine stopped: %w", err)
	}
	return nil
}
