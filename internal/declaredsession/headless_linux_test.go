//go:build linux

package declaredsession

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// These start a real /bin/sh child through spawnHeadless, the production
// headless spawner. No scope, socket or service manager is involved.

func readAllChild(t *testing.T, child holderChild) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out strings.Builder
	buffer := make([]byte, 4096)
	for {
		n, err := child.Read(ctx, buffer)
		out.Write(buffer[:n])
		if errors.Is(err, io.EOF) {
			return out.String()
		}
		if err != nil {
			t.Fatalf("read: %v after %q", err, out.String())
		}
	}
}

func TestSpawnHeadlessHasNoTerminalAndKeepsOutputOrder(t *testing.T) {
	script := `echo one; echo two >&2; echo three; ` +
		`if [ -t 0 ] || [ -t 1 ] || [ -t 2 ]; then echo has-tty; else echo no-tty; fi; ` +
		`read line || echo stdin-empty; ` +
		`if (: </dev/tty) 2>/dev/null; then echo has-ctty; else echo no-ctty; fi; exit 7`
	d := Declaration{Cwd: "/"}
	child, err := spawnHeadless(d, []string{"/bin/sh", "-c", script}, []string{"PATH=/usr/bin:/bin"}, 1)
	if err != nil {
		if child != nil {
			<-child.Exited()
			_, _ = child.Reap()
			_ = child.Close()
		}
		t.Fatal(err)
	}
	if child.Identity().PID <= 0 {
		t.Fatal("no observed identity")
	}
	// The child is its own group leader, as on the PTY path, so group
	// termination never reaches the holder.
	if pgid, err := unix.Getpgid(child.Identity().PID); err == nil && pgid != child.Identity().PID {
		t.Fatalf("headless child is not a group leader (pgid %d)", pgid)
	}
	if n, err := child.Write(context.Background(), []byte("typed\n")); n != 0 || err == nil {
		t.Fatal("headless child accepted input")
	}
	if child.Resize(100, 40) == nil {
		t.Fatal("headless child accepted a resize")
	}
	if child.Repaint() != nil {
		t.Fatal("headless repaint should be a no-op")
	}
	out := readAllChild(t, child)
	if out != "one\ntwo\nthree\nno-tty\nstdin-empty\nno-ctty\n" {
		t.Fatalf("output order or terminal state wrong: %q", out)
	}
	if strings.Contains(out, "has-") {
		t.Fatalf("headless child has a terminal: %q", out)
	}
	select {
	case <-child.Exited():
	case <-time.After(10 * time.Second):
		t.Fatal("child did not exit")
	}
	exit, err := child.Reap()
	if err != nil || exit.Code != 7 {
		t.Fatalf("exit %+v err %v", exit, err)
	}
	if child.Close() != nil {
		t.Fatal("close failed")
	}
}

func TestSpawnHeadlessGroupSignalStopsTheLoop(t *testing.T) {
	d := Declaration{Cwd: "/"}
	child, err := spawnHeadless(d, []string{"/bin/sh", "-c", "while :; do echo tick; sleep 0.05; done"}, []string{"PATH=/usr/bin:/bin"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Drain until every writer in the group is gone (no t.Fatal here).
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		buffer := make([]byte, 4096)
		for {
			if _, err := child.Read(ctx, buffer); err != nil {
				return
			}
		}
	}()
	time.Sleep(150 * time.Millisecond)
	if err := child.SignalGroup(int(unix.SIGTERM)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-child.Exited():
	case <-time.After(10 * time.Second):
		t.Fatal("loop survived its group signal")
	}
	wg.Wait()
	exit, err := child.Reap()
	if err != nil || exit.Signal != int(unix.SIGTERM) {
		t.Fatalf("exit %+v err %v", exit, err)
	}
	_ = child.Close()
}

func TestSpawnHeadlessRefusesRelativeExecutable(t *testing.T) {
	if child, err := spawnHeadless(Declaration{Cwd: "/"}, []string{"sh"}, nil, 1); child != nil || !errors.Is(err, ErrConfig) {
		t.Fatal("relative executable started")
	}
}
