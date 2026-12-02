//go:build linux

package housekeeping

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestObserveOpenHandlesIsPositiveEvidenceOnly(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "held")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if got := ObserveOpenHandles(context.Background(), root); got != Yes {
		t.Fatalf("open fixture: got %q, want yes", got)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := ObserveOpenHandles(context.Background(), root); got != Unknown {
		t.Fatalf("closed fixture: got %q, want unknown", got)
	}
}

func TestObserveOpenHandlesInvalidInputRemainsUnknown(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		ctx  context.Context
		path string
	}{
		{context.Background(), "relative"},
		{context.Background(), link},
		{ctx, root},
		{nil, root},
	} {
		if got := ObserveOpenHandles(tc.ctx, tc.path); got != Unknown {
			t.Fatalf("invalid input: got %q, want unknown", got)
		}
	}
}

func TestObserveOpenHandlesSeesProcessWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHousekeepingCWDHelper$")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CITADEL_HOUSEKEEPING_CWD_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("fixture child: %v", err)
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("fixture child did not start: %v", err)
	}
	if got := ObserveOpenHandles(ctx, root); got != Yes {
		t.Fatalf("active cwd: got %q, want yes", got)
	}
}

func TestHousekeepingCWDHelper(t *testing.T) {
	if os.Getenv("CITADEL_HOUSEKEEPING_CWD_HELPER") != "1" {
		return
	}
	_, _ = os.Stdout.WriteString("ready\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestObserveOpenHandlesSeesActiveExecutable(t *testing.T) {
	root := t.TempDir()
	source, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	copyPath := filepath.Join(root, "fixture-binary")
	destination, err := os.OpenFile(copyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(destination, source); err != nil {
		_ = destination.Close()
		t.Fatal(err)
	}
	if err := destination.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, copyPath, "-test.run=^TestHousekeepingExecutableHelper$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "CITADEL_HOUSEKEEPING_EXEC_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("fixture child: %v", err)
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("fixture child did not start: %v", err)
	}
	if got := ObserveOpenHandles(ctx, root); got != Yes {
		t.Fatalf("active executable: got %q, want yes", got)
	}
}

func TestHousekeepingExecutableHelper(t *testing.T) {
	if os.Getenv("CITADEL_HOUSEKEEPING_EXEC_HELPER") != "1" {
		return
	}
	_, _ = os.Stdout.WriteString("ready\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
}
