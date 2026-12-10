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

	"golang.org/x/sys/unix"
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

// serveRefusing runs Serve for at most 2s. A refused location returns its error
// at once; a Serve that was wrongly accepted is stopped at the deadline and
// returns nil, so a missing refusal fails the caller's check instead of hanging.
func serveRefusing(cfg Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return Serve(ctx, cfg)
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

// A path of 108 bytes or more binds (the bind goes through a short descriptor
// path) but no client could connect to it, so it is refused up front and nothing
// is created.
func TestServeRefusesASocketPathClientsCannotConnectTo(t *testing.T) {
	base := shortDir(t)
	dir := filepath.Join(base, "d")
	pathOfLen := func(n int) string {
		name := strings.Repeat("s", n-len(dir)-1)
		return filepath.Join(dir, name)
	}
	long := pathOfLen(MaxSocketPathBytes + 1)
	if len(long) != 108 {
		t.Fatalf("test path is %d bytes", len(long))
	}
	err := serveRefusing(Config{Path: long, AllowedUIDs: []uint32{uint32(os.Getuid())}, Handler: http.NotFoundHandler()})
	if !errors.Is(err, ErrSocketPathTooLong) || !strings.Contains(err.Error(), "108") {
		t.Fatalf("want a clear too-long error, got %v", err)
	}
	if _, statErr := os.Lstat(dir); !os.IsNotExist(statErr) {
		t.Errorf("a refused path still created %s", dir)
	}

	// The longest path a client can use is served, and a client can connect to it.
	ok := pathOfLen(MaxSocketPathBytes)
	if len(ok) != 107 {
		t.Fatalf("test path is %d bytes", len(ok))
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, Config{Path: ok, AllowedUIDs: []uint32{uint32(os.Getuid())}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "served") })})
	}()
	defer func() { cancel(); <-done }()
	var got string
	var gerr error
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if got, gerr = get(ok); gerr == nil {
			break
		}
	}
	if gerr != nil || got != "served" {
		t.Fatalf("107-byte path: %q %v", got, gerr)
	}
}

// In the newly-created branch the name is not trusted after Mkdir: whatever is
// opened must be the empty directory just made, with no more permission than
// asked for. Each case swaps a different directory in between the two.
func TestServeRefusesADirectorySwappedInAfterItWasCreated(t *testing.T) {
	own := []uint32{uint32(os.Getuid())}
	for name, prepare := range map[string]func(t *testing.T, dir string){
		"not empty": func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "planted"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"wider mode": func(t *testing.T, dir string) {
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := shortDir(t)
			sockDir := filepath.Join(base, "sock")
			afterMkdir = func() {
				if err := os.Rename(sockDir, filepath.Join(base, "made")); err != nil {
					t.Error(err)
				}
				if err := os.Mkdir(sockDir, 0o700); err != nil {
					t.Error(err)
				}
				prepare(t, sockDir)
			}
			t.Cleanup(func() { afterMkdir = nil })
			err := serveRefusing(Config{Path: filepath.Join(sockDir, "c.sock"), AllowedUIDs: own, Handler: http.NotFoundHandler()})
			if !errors.Is(err, ErrSocketUnsafe) || !strings.Contains(err.Error(), "just created") {
				t.Fatalf("want a refusal saying the directory is not the one just created, got %v", err)
			}
			if _, statErr := os.Lstat(filepath.Join(sockDir, "c.sock")); !os.IsNotExist(statErr) {
				t.Error("a socket was created in the swapped-in directory")
			}
		})
	}
}

// The directory must belong to the node user. A directory owned by anyone else is
// refused (the owner lookup is a seam so this needs no root).
func TestServeRefusesADirectoryOwnedBySomeoneElse(t *testing.T) {
	prev := nodeUID
	nodeUID = func() int { return os.Getuid() + 1 }
	t.Cleanup(func() { nodeUID = prev })

	for name, prepare := range map[string]func(dir string){
		"existing directory": func(dir string) {},
		"created directory":  nil,
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(shortDir(t), "sock")
			if prepare != nil {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			err := serveRefusing(Config{Path: filepath.Join(dir, "c.sock"), AllowedUIDs: []uint32{uint32(os.Getuid())}, Handler: http.NotFoundHandler()})
			if !errors.Is(err, ErrSocketUnsafe) || !strings.Contains(err.Error(), "not owned") {
				t.Fatalf("want a refusal naming the owner, got %v", err)
			}
			if _, statErr := os.Lstat(filepath.Join(dir, "c.sock")); !os.IsNotExist(statErr) {
				t.Error("a socket was created in a directory owned by someone else")
			}
		})
	}
}

// chmodSocketAt changes only the socket this call created: a different socket at
// the name (swapped in after the bind) keeps its mode.
func TestChmodSocketAtRefusesAReplacedSocket(t *testing.T) {
	dir := shortDir(t)
	name := "c.sock"
	path := filepath.Join(dir, name)
	makeStaleSocket(t, path)
	var want unix.Stat_t
	if err := unix.Lstat(path, &want); err != nil {
		t.Fatal(err)
	}
	// Replace it with another socket (a different inode) and a distinctive mode.
	// The first is kept (renamed) so its inode number cannot be handed out again.
	if err := os.Rename(path, filepath.Join(dir, "kept.sock")); err != nil {
		t.Fatal(err)
	}
	if other := makeStaleSocket(t, path); other == want.Ino {
		t.Fatal("the replacement has the same inode")
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	df, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer df.Close()

	err = chmodSocketAt(int(df.Fd()), name, &want, 0o666)
	if !errors.Is(err, ErrSocketUnsafe) {
		t.Fatalf("a replaced socket must be refused, got %v", err)
	}
	if got := modeOf(t, path); got != 0o640 {
		t.Errorf("the replacement socket was re-moded to %o", got)
	}

	// The matching inode is changed.
	var cur unix.Stat_t
	if err := unix.Lstat(path, &cur); err != nil {
		t.Fatal(err)
	}
	if err := chmodSocketAt(int(df.Fd()), name, &cur, 0o666); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(t, path); got != 0o666 {
		t.Errorf("mode %o, want 666", got)
	}
}

// On exit only the socket this call created is removed: one that replaced it
// while serving is left alone.
func TestServeCleanupLeavesAReplacementSocketAlone(t *testing.T) {
	s := startServer(t, []uint32{uint32(os.Getuid())})
	if err := os.Remove(s.path); err != nil {
		t.Fatal(err)
	}
	replacement := makeStaleSocket(t, s.path)

	s.cancel()
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not stop")
	}
	st, err := os.Lstat(s.path)
	if err != nil {
		t.Fatalf("the replacement socket was removed on exit: %v", err)
	}
	if st.Sys().(*syscall.Stat_t).Ino != replacement {
		t.Error("the socket at the path is not the replacement")
	}
}

// The parent only needs to be searchable: a socket directory under a parent this
// user can traverse but not list (mode 0311) is served, created or existing.
func TestServeWorksUnderAParentThatCannotBeListed(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any directory")
	}
	for _, existing := range []bool{false, true} {
		parent := shortDir(t)
		sockDir := filepath.Join(parent, "sock")
		if existing {
			if err := os.Mkdir(sockDir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(parent, 0o311); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
		path := filepath.Join(sockDir, "c.sock")
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- Serve(ctx, Config{Path: path, AllowedUIDs: []uint32{uint32(os.Getuid())}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "served") })})
		}()
		var got string
		var err error
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			select {
			case serr := <-done:
				t.Fatalf("existing=%v: Serve returned %v", existing, serr)
			default:
			}
			if got, err = get(path); err == nil {
				break
			}
		}
		if err != nil || got != "served" {
			t.Errorf("existing=%v: %q %v", existing, got, err)
		}
		cancel()
		<-done
	}
}
