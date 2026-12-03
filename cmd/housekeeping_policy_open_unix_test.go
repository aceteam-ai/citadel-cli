//go:build linux || darwin

package cmd

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestHousekeepingPolicyOpenRefusesLinkAndDoesNotBlockOnPipe(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(target, []byte(`{"version":1,"targets":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if file, err := openHousekeepingPolicy(link); err == nil {
		_ = file.Close()
		t.Fatal("followed a policy symlink")
	}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		mode os.FileMode
		err  error
	}
	done := make(chan result, 1)
	go func() {
		file, err := openHousekeepingPolicy(pipe)
		if err != nil {
			done <- result{err: err}
			return
		}
		info, statErr := file.Stat()
		closeErr := file.Close()
		if statErr != nil {
			done <- result{err: statErr}
		} else if closeErr != nil {
			done <- result{err: closeErr}
		} else {
			done <- result{mode: info.Mode()}
		}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.mode&os.ModeNamedPipe == 0 {
			t.Fatalf("policy pipe was not identified: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("policy pipe open blocked")
	}
}
