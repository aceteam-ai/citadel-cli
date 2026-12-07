//go:build linux

package meshclient

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// shortDir returns a short temp dir: unix socket paths are limited to ~108 bytes
// and t.TempDir() embeds the test name.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "mc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

type served struct {
	path   string
	cancel context.CancelFunc
	done   chan error
	hits   *int32
}

func startServer(t *testing.T, allowed []uint32) *served {
	t.Helper()
	dir := shortDir(t)
	path := filepath.Join(dir, "sock", "client.sock")
	var hits int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = io.WriteString(w, "served")
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, Config{Path: path, AllowedUIDs: allowed, Handler: h})
		close(done)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSocket != 0 {
			// The chmod to the final mode follows the listen; wait for it.
			time.Sleep(20 * time.Millisecond)
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("Serve did not stop")
		}
	})
	return &served{path: path, cancel: cancel, done: done, hits: &hits}
}

func get(path string) (string, error) {
	c := NewHTTPClient(path)
	c.Timeout = 3 * time.Second
	resp, err := c.Get(BaseURL + "/x")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), nil
}

func TestServeAdmitsAListedUser(t *testing.T) {
	s := startServer(t, []uint32{uint32(os.Getuid())})
	got, err := get(s.path)
	if err != nil || got != "served" {
		t.Fatalf("listed user refused: %q %v", got, err)
	}
}

func TestServeRefusesAnUnlistedUserBeforeTheHandlerRuns(t *testing.T) {
	s := startServer(t, []uint32{uint32(os.Getuid()) + 1})
	if got, err := get(s.path); err == nil {
		t.Fatalf("an unlisted user was served: %q", got)
	}
	if n := atomic.LoadInt32(s.hits); n != 0 {
		t.Fatalf("handler ran %d time(s) for an unlisted user", n)
	}
}

func TestServeWithEmptyAllowlistCreatesNothing(t *testing.T) {
	dir := shortDir(t)
	path := filepath.Join(dir, "sock", "client.sock")
	err := Serve(context.Background(), Config{Path: path, AllowedUIDs: nil, Handler: http.NotFoundHandler()})
	if err == nil {
		t.Fatal("empty allowlist must not serve")
	}
	if _, statErr := os.Stat(filepath.Dir(path)); !os.IsNotExist(statErr) {
		t.Errorf("an empty allowlist still created %s", filepath.Dir(path))
	}
}

func TestServeOwnerOnlyAndOpenModes(t *testing.T) {
	own := uint32(os.Getuid())
	s := startServer(t, []uint32{own})
	st, err := os.Stat(s.path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("owner-only socket mode: %v %v", st, err)
	}
	if d, _ := os.Stat(filepath.Dir(s.path)); d.Mode().Perm() != 0o700 {
		t.Errorf("owner-only dir mode %o", d.Mode().Perm())
	}

	s2 := startServer(t, []uint32{own, own + 5})
	st, _ = os.Stat(s2.path)
	if st.Mode().Perm() != 0o666 {
		t.Errorf("socket for another admitted user must be connectable, mode %o", st.Mode().Perm())
	}
	if d, _ := os.Stat(filepath.Dir(s2.path)); d.Mode().Perm() != 0o711 {
		t.Errorf("dir mode %o, want 0711 (traversable, not listable)", d.Mode().Perm())
	}
	// The unlisted-user check, not the mode, is the boundary: our own uid is on
	// the list here, so this connection is served, and an unlisted one is not.
	if got, err := get(s2.path); err != nil || got != "served" {
		t.Errorf("%q %v", got, err)
	}
}

func TestServeRemovesItsSocketOnExit(t *testing.T) {
	s := startServer(t, []uint32{uint32(os.Getuid())})
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		t.Fatal("did not stop")
	}
	if _, err := os.Lstat(s.path); !os.IsNotExist(err) {
		t.Errorf("socket left behind: %v", err)
	}
}

func TestServeRefusesUnsafeLocations(t *testing.T) {
	own := []uint32{uint32(os.Getuid())}
	h := http.NotFoundHandler()

	// A directory other users can write to.
	loose := shortDir(t)
	if err := os.Chmod(loose, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := Serve(context.Background(), Config{Path: filepath.Join(loose, "c.sock"), AllowedUIDs: own, Handler: h}); !errors.Is(err, ErrSocketUnsafe) {
		t.Errorf("world-writable dir: %v", err)
	}

	// A non-socket already at the path.
	dir := shortDir(t)
	path := filepath.Join(dir, "c.sock")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Serve(context.Background(), Config{Path: path, AllowedUIDs: own, Handler: h}); !errors.Is(err, ErrSocketUnsafe) {
		t.Errorf("regular file at path: %v", err)
	}
	if b, _ := os.ReadFile(path); !strings.HasPrefix(string(b), "x") {
		t.Error("the file at the path was clobbered")
	}

	// A symlinked directory.
	real := shortDir(t)
	link := filepath.Join(shortDir(t), "l")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := Serve(context.Background(), Config{Path: filepath.Join(link, "c.sock"), AllowedUIDs: own, Handler: h}); !errors.Is(err, ErrSocketUnsafe) {
		t.Errorf("symlinked dir: %v", err)
	}
}

func TestServeReplacesAStaleSocket(t *testing.T) {
	s := startServer(t, []uint32{uint32(os.Getuid())})
	// Simulate a crash: the server is killed without cleanup by leaving the
	// socket file, then a new Serve takes over the same path.
	s.cancel()
	<-s.done
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, Config{Path: s.path, AllowedUIDs: []uint32{uint32(os.Getuid())}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "again") })})
	}()
	deadline := time.Now().Add(3 * time.Second)
	var got string
	var err error
	for time.Now().Before(deadline) {
		if got, err = get(s.path); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || got != "again" {
		t.Fatalf("%q %v", got, err)
	}
	cancel()
	<-done
}

func modeOf(t *testing.T, p string) os.FileMode {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

func serveBriefly(t *testing.T, path string, allowed []uint32) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, Config{Path: path, AllowedUIDs: allowed, Handler: http.NotFoundHandler()})
	}()
	select {
	case err := <-done:
		cancel()
		return err
	case <-time.After(300 * time.Millisecond):
		cancel()
		return <-done
	}
}

// A shared directory (here: one holding other files, like /run or a home dir)
// must never have its mode changed by serving a socket in it.
func TestServeNeverChangesAnExistingSharedDirectoryMode(t *testing.T) {
	own := uint32(os.Getuid())
	for name, allowed := range map[string][]uint32{
		"owner only":        {own},
		"another user too":  {own, own + 5},
		"only another user": {own + 5},
	} {
		t.Run(name, func(t *testing.T) {
			dir := shortDir(t)
			if err := os.WriteFile(filepath.Join(dir, "unrelated"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := serveBriefly(t, filepath.Join(dir, "c.sock"), allowed); err != nil {
				t.Fatalf("a shared 0755 directory already fits and must be usable: %v", err)
			}
			if got := modeOf(t, dir); got != 0o755 {
				t.Fatalf("shared directory mode changed to %o", got)
			}
		})
	}
}

func TestServeRefusesASharedDirectoryOthersCannotTraverseWithoutChangingIt(t *testing.T) {
	own := uint32(os.Getuid())
	dir := shortDir(t)
	if err := os.WriteFile(filepath.Join(dir, "unrelated"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	err := serveBriefly(t, filepath.Join(dir, "c.sock"), []uint32{own + 5})
	if !errors.Is(err, ErrSocketUnsafe) || !strings.Contains(err.Error(), "dedicated") {
		t.Fatalf("want a clear refusal naming a dedicated directory, got %v", err)
	}
	if got := modeOf(t, dir); got != 0o700 {
		t.Fatalf("refused directory mode changed to %o", got)
	}
}

// A directory used only for the socket (left by an earlier start) may be
// re-moded when the allowlist changes.
func TestServeAdjustsADedicatedSocketDirectory(t *testing.T) {
	own := uint32(os.Getuid())
	dir := shortDir(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := serveBriefly(t, filepath.Join(dir, "c.sock"), []uint32{own}); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, dir); got != 0o700 {
		t.Errorf("dedicated dir for owner-only: %o", got)
	}
	if err := serveBriefly(t, filepath.Join(dir, "c.sock"), []uint32{own, own + 5}); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, dir); got != 0o711 {
		t.Errorf("dedicated dir for another user: %o", got)
	}
}

// makeStaleSocket leaves a socket file at path with no listener, as a crashed
// process would, and returns its inode.
func makeStaleSocket(t *testing.T, path string) uint64 {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	_ = ln.Close()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(*syscall.Stat_t).Ino
}

// The directory is verified once and every later step goes through that
// verified handle. Replacing the directory with a link between the check and the
// calls must not make the stale-socket removal, the bind or the chmod touch the
// link's target.
func TestServeStaysInTheVerifiedDirectoryWhenItIsSwappedForASymlink(t *testing.T) {
	own := uint32(os.Getuid())
	base := shortDir(t)
	sockDir := filepath.Join(base, "sock")
	moved := filepath.Join(base, "moved")
	evil := filepath.Join(base, "evil")
	if err := os.Mkdir(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(evil, 0o700); err != nil {
		t.Fatal(err)
	}
	makeStaleSocket(t, filepath.Join(sockDir, "client.sock"))
	evilIno := makeStaleSocket(t, filepath.Join(evil, "client.sock"))
	if err := os.Chmod(filepath.Join(evil, "client.sock"), 0o644); err != nil {
		t.Fatal(err)
	}

	afterDirCheck = func() {
		if err := os.Rename(sockDir, moved); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(evil, sockDir); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterDirCheck = nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, Config{Path: filepath.Join(sockDir, "client.sock"), AllowedUIDs: []uint32{own}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "served") })})
	}()

	// The socket appears in the directory that was verified, owner-only.
	movedSock := filepath.Join(moved, "client.sock")
	deadline := time.Now().Add(3 * time.Second)
	var served string
	var err error
	for time.Now().Before(deadline) {
		if st, e := os.Lstat(movedSock); e == nil && st.Mode()&os.ModeSocket != 0 && st.Mode().Perm() == 0o600 {
			if served, err = get(movedSock); err == nil {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || served != "served" {
		t.Fatalf("not served from the verified directory: %q %v", served, err)
	}

	// The link's target was not touched: same socket, same mode.
	st, err := os.Lstat(filepath.Join(evil, "client.sock"))
	if err != nil {
		t.Fatalf("the swapped-in directory's socket was removed: %v", err)
	}
	if st.Sys().(*syscall.Stat_t).Ino != evilIno || st.Mode().Perm() != 0o644 {
		t.Errorf("the swapped-in directory's socket was replaced or re-moded (mode %o)", st.Mode().Perm())
	}

	// Cleanup on exit also stays in the verified directory.
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not stop")
	}
	if _, err := os.Lstat(movedSock); !os.IsNotExist(err) {
		t.Errorf("socket left behind in the verified directory: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(evil, "client.sock")); err != nil {
		t.Errorf("cleanup removed the swapped-in directory's socket: %v", err)
	}
}

// A parent another user could write to (group or other) is refused: they could
// swap the socket for a link between the checks and the calls.
func TestServeRefusesAGroupOrOtherWritableParent(t *testing.T) {
	own := []uint32{uint32(os.Getuid())}
	for _, mode := range []os.FileMode{0o770, 0o707, 0o722, 0o777} {
		dir := shortDir(t)
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		err := Serve(context.Background(), Config{Path: filepath.Join(dir, "c.sock"), AllowedUIDs: own, Handler: http.NotFoundHandler()})
		if !errors.Is(err, ErrSocketUnsafe) {
			t.Errorf("parent mode %o: %v", mode, err)
		}
		if _, statErr := os.Lstat(filepath.Join(dir, "c.sock")); !os.IsNotExist(statErr) {
			t.Errorf("parent mode %o: a socket was created anyway", mode)
		}
	}
}

// The socket has its own in-flight cap.
func TestServeLimitsInFlightRequestsOnTheSocketItself(t *testing.T) {
	hold := make(chan struct{})
	entered := make(chan struct{}, 2)
	path := filepath.Join(shortDir(t), "sock", "client.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, Config{Path: path, AllowedUIDs: []uint32{uint32(os.Getuid())}, MaxInFlight: 1, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			<-hold
		})})
	}()
	t.Cleanup(func() { close(hold); cancel(); <-done })
	c := NewHTTPClient(path)
	c.Timeout = 5 * time.Second
	// Retry the first request until the server is up and the handler holds the slot.
	go func() {
		for i := 0; i < 100; i++ {
			resp, e := c.Post(BaseURL+"/v1/chat/completions", "application/json", strings.NewReader("{}"))
			if e == nil {
				resp.Body.Close()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the first request never reached the handler")
	}
	resp, err := c.Post(BaseURL+"/v1/chat/completions", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second request on a full socket = %d, want 429", resp.StatusCode)
	}
}
