//go:build linux

package cirunner

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadHookFactsDoesNotBlockOnJobFIFO(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "slot01", "facts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, factsFile), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan hookFacts, 1)
	go func() { done <- readHookFacts(root, "slot01") }()
	select {
	case got := <-done:
		if got != (hookFacts{}) {
			t.Fatalf("FIFO produced facts: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("job-owned FIFO blocked the account reset")
	}
}
