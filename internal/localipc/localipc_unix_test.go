//go:build !windows

package localipc

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shortDir keeps socket paths under the sun_path limit on every OS.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "lipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestListenDialRoundTrip(t *testing.T) {
	dir := shortDir(t)
	ln, err := Listen(dir)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()
	fi, err := os.Stat(SocketPath(dir))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket should be owner-only: %v %v", fi, err)
	}
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		line, _ := bufio.NewReader(c).ReadString('\n')
		_, _ = c.Write([]byte("echo " + line))
	}()
	c, err := Dial(ctx(t), dir)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("hi\n")); err != nil {
		t.Fatal(err)
	}
	got, _ := bufio.NewReader(c).ReadString('\n')
	if got != "echo hi\n" {
		t.Fatalf("got %q", got)
	}
}

func TestDialWithNothingListeningIsNotServing(t *testing.T) {
	dir := shortDir(t)
	if _, err := Dial(ctx(t), dir); !errors.Is(err, ErrNotServing) {
		t.Fatalf("no dir: want ErrNotServing, got %v", err)
	}
	// A socket a killed serve left behind.
	ln, err := Listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*ownerListener).Listener.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()
	if _, err := os.Lstat(SocketPath(dir)); err != nil {
		t.Fatalf("stale socket should remain for this test: %v", err)
	}
	if _, err := Dial(ctx(t), dir); !errors.Is(err, ErrNotServing) {
		t.Fatalf("stale socket: want ErrNotServing, got %v", err)
	}
	// The next owner replaces it.
	ln2, err := Listen(dir)
	if err != nil {
		t.Fatalf("Listen over a stale socket: %v", err)
	}
	defer ln2.Close()
	go func() {
		if c, err := ln2.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	c, err := Dial(ctx(t), dir)
	if err != nil {
		t.Fatalf("Dial after replace: %v", err)
	}
	_ = c.Close()
}

func TestListenRefusesANonSocketAtThePath(t *testing.T) {
	dir := shortDir(t)
	if err := os.MkdirAll(filepath.Join(dir, dirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(SocketPath(dir), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(dir); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("want a refusal, got %v", err)
	}
	if data, _ := os.ReadFile(SocketPath(dir)); string(data) != "x" {
		t.Fatal("Listen must not remove a file that is not a socket")
	}
}

func TestListenMakesTheDirOwnerOnly(t *testing.T) {
	dir := shortDir(t)
	ipc := filepath.Join(dir, dirName)
	if err := os.Mkdir(ipc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ipc, 0o777); err != nil {
		t.Fatal(err)
	}
	ln, err := Listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	fi, _ := os.Stat(ipc)
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("ipc dir mode %v, want 0700", fi.Mode().Perm())
	}
}

func TestDialRefusesADirOthersCanWrite(t *testing.T) {
	dir := shortDir(t)
	ln, err := Listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(filepath.Join(dir, dirName), 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := Dial(ctx(t), dir); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("want ErrNotOwner, got %v", err)
	}
}

func TestDialRefusesASymlinkedDir(t *testing.T) {
	dir := shortDir(t)
	real := shortDir(t)
	if err := os.Mkdir(filepath.Join(real, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(real, "x"), filepath.Join(dir, dirName)); err != nil {
		t.Fatal(err)
	}
	if _, err := Dial(ctx(t), dir); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("want ErrNotOwner, got %v", err)
	}
	if _, err := Listen(dir); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("Listen: want ErrNotOwner, got %v", err)
	}
}

func TestListenRefusesATooLongPath(t *testing.T) {
	dir := filepath.Join(shortDir(t), strings.Repeat("d", 120))
	if _, err := Listen(dir); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("want a too-long refusal, got %v", err)
	}
}
