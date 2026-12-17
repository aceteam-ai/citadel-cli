//go:build unix

package jobs

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestFileReadBytes_FIFORefusedWithoutBlocking proves a FIFO in the workspace
// is refused promptly instead of blocking the worker in open or read.
func TestFileReadBytes_FIFORefusedWithoutBlocking(t *testing.T) {
	ws := setupWorkspace(t)
	fifo := filepath.Join(ws, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	for _, payload := range []map[string]string{
		{"path": fifo},
		{"path": fifo, "offset": "0", "length": "16"},
	} {
		done := make(chan error, 1)
		go func() {
			_, err := NewFileReadBytesHandler(ws).Execute(JobContext{}, makeJob(payload))
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("payload %v: err = %v, want a non-regular file refusal", payload, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("payload %v: FIFO read blocked the handler", payload)
		}
	}
}
