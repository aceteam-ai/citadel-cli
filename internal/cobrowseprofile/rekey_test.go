package cobrowseprofile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nodevault"
)

const (
	rekeyWeakPIN = "654321"
	rekeyStrong  = "harbor violet tundra mosaic"
)

// sealProfileWith seals a profile holding cookie under the vault session sess,
// the way a profile saved before #1647 sits on disk under a short master PIN.
func sealProfileWith(t *testing.T, sess *nodevault.Session, baseDir, name, cookie string) {
	t.Helper()
	sealProfileAt(t, sess, storePath(baseDir, name), name, cookie)
}

// sealProfileAt seals a profile for name and writes it to path.
func sealProfileAt(t *testing.T, sess *nodevault.Session, path, name, cookie string) {
	t.Helper()
	work := t.TempDir()
	writeCookie(t, work, "Default/Cookies", cookie)
	plain, err := buildTar(work)
	if err != nil {
		t.Fatalf("buildTar: %v", err)
	}
	blob, err := sess.Seal(contextPrefix+name, plain)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := writeFileAtomic(path, blob, 0o600); err != nil {
		t.Fatalf("write blob: %v", err)
	}
}

func weakVaultWithProfile(t *testing.T, name, cookie string) string {
	t.Helper()
	baseDir := t.TempDir()
	v := nodevault.Open(baseDir)
	if err := v.SetPIN(rekeyWeakPIN, nodevault.DefaultPolicy(), true); err != nil {
		t.Fatalf("SetPIN: %v", err)
	}
	sess, err := v.Unlock(rekeyWeakPIN)
	if err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	defer sess.Lock()
	sealProfileWith(t, sess, baseDir, name, cookie)
	return baseDir
}

func readCookie(t *testing.T, baseDir, name, secret string) string {
	t.Helper()
	h, err := OpenHandle(baseDir, name, secret, nodevault.Open(baseDir))
	if err != nil {
		t.Fatalf("OpenHandle: %v", err)
	}
	defer h.Close()
	work := t.TempDir()
	if err := h.Materialize(work); err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(work, "Default", "Cookies"))
	if err != nil {
		t.Fatalf("read cookie: %v", err)
	}
	return string(got)
}

// TestRotateSecretWeakToStrongRekeysProfiles is #1649's review item: rotating a
// short master PIN to a passphrase replaces the key and re-seals saved profiles,
// so an old vault header plus the old PIN no longer opens them. Mutation check:
// RotateSecret always calling ChangePIN keeps the old key, the old session
// opens the new blob and this fails.
func TestRotateSecretWeakToStrongRekeysProfiles(t *testing.T) {
	const name, cookie = "work", "COOKIE-rekey-1"
	baseDir := weakVaultWithProfile(t, name, cookie)
	v := nodevault.Open(baseDir)
	headerPath := filepath.Join(baseDir, nodevault.DirName, "vault.yaml")
	oldHeader, err := os.ReadFile(headerPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := RotateSecret(baseDir, rekeyWeakPIN, rekeyStrong, nodevault.DefaultPolicy(), true); err != nil {
		t.Fatalf("RotateSecret: %v", err)
	}
	if _, err := os.Stat(stagedPath(storePath(baseDir, name))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged copy left after a clean rotation: %v", err)
	}
	if got := readCookie(t, baseDir, name, rekeyStrong); got != cookie {
		t.Fatalf("profile after rotation = %q, want %q", got, cookie)
	}

	blob, err := os.ReadFile(storePath(baseDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(headerPath, oldHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	stale, err := v.Unlock(rekeyWeakPIN)
	if err != nil {
		t.Fatalf("Unlock old header copy: %v", err)
	}
	defer stale.Lock()
	if _, err := stale.Unseal(contextPrefix+name, blob); err == nil {
		t.Fatal("old vault header and old PIN open the re-sealed profile")
	}
}

// TestRotateSecretStrongOnlyRewraps: a current secret already at-rest grade
// keeps the key, so saved blobs are untouched.
func TestRotateSecretStrongOnlyRewraps(t *testing.T) {
	const name = "keep"
	baseDir := t.TempDir()
	v := nodevault.Open(baseDir)
	if err := v.SetPIN(rekeyStrong, nodevault.DefaultPolicy(), true); err != nil {
		t.Fatalf("SetPIN: %v", err)
	}
	sess, err := v.Unlock(rekeyStrong)
	if err != nil {
		t.Fatal(err)
	}
	sealProfileWith(t, sess, baseDir, name, "COOKIE-keep")
	sess.Lock()
	before, err := os.ReadFile(storePath(baseDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err := RotateSecret(baseDir, rekeyStrong, testPIN, nodevault.DefaultPolicy(), true); err != nil {
		t.Fatalf("RotateSecret: %v", err)
	}
	after, err := os.ReadFile(storePath(baseDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("a re-wrap rotation rewrote a saved profile")
	}
	if got := readCookie(t, baseDir, name, testPIN); got != "COOKIE-keep" {
		t.Fatalf("profile after re-wrap = %q", got)
	}
}

// TestRotateSecretRefusesWhileProfileOpen: a profile held by a session would
// re-seal under the old key after the rotation, so the rotation refuses and the
// old secret stays in force.
func TestRotateSecretRefusesWhileProfileOpen(t *testing.T) {
	const name = "busy"
	baseDir := weakVaultWithProfile(t, name, "COOKIE-busy")
	sp := storePath(baseDir, name)
	if err := acquireProfileLock(sp); err != nil {
		t.Fatal(err)
	}
	err := RotateSecret(baseDir, rekeyWeakPIN, rekeyStrong, nodevault.DefaultPolicy(), true)
	releaseProfileLock(sp)
	if !errors.Is(err, ErrProfilesInUse) {
		t.Fatalf("RotateSecret with an open profile = %v, want ErrProfilesInUse", err)
	}
	if err := nodevault.Open(baseDir).VerifyPIN(rekeyWeakPIN); err != nil {
		t.Fatalf("old PIN after refused rotation: %v", err)
	}
}

// TestRotateSecretUnreadableProfileRefuses: a blob the current key cannot open
// stops the rotation before anything is committed or staged.
func TestRotateSecretUnreadableProfileRefuses(t *testing.T) {
	const name = "bad"
	baseDir := weakVaultWithProfile(t, name, "COOKIE-bad")
	if err := writeFileAtomic(storePath(baseDir, name), []byte("not a sealed blob"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RotateSecret(baseDir, rekeyWeakPIN, rekeyStrong, nodevault.DefaultPolicy(), true); err == nil {
		t.Fatal("RotateSecret succeeded with an unreadable profile")
	}
	if err := nodevault.Open(baseDir).VerifyPIN(rekeyWeakPIN); err != nil {
		t.Fatalf("old PIN after refused rotation: %v", err)
	}
	if _, err := os.Stat(stagedPath(storePath(baseDir, name))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged copy left after a refused rotation: %v", err)
	}
}

// TestMaterializeSettlesStagedCopy covers a crash on either side of the vault
// header write: a staged copy that opens under the current key was committed
// and is used, one that does not was never committed and is discarded.
// Mutation check: Materialize reading the blob directly ignores the committed
// copy and returns the stale cookie.
func TestMaterializeSettlesStagedCopy(t *testing.T) {
	baseDir := t.TempDir()
	v := nodevault.Open(baseDir)
	if err := v.SetPIN(rekeyStrong, nodevault.DefaultPolicy(), true); err != nil {
		t.Fatal(err)
	}
	cur, err := v.Unlock(rekeyStrong)
	if err != nil {
		t.Fatal(err)
	}
	other := nodevault.Open(t.TempDir())
	if err := other.SetPIN(rekeyStrong, nodevault.DefaultPolicy(), true); err != nil {
		t.Fatal(err)
	}
	foreign, err := other.Unlock(rekeyStrong)
	if err != nil {
		t.Fatal(err)
	}

	// Committed: blob under an old key, staged copy under the current key.
	sealProfileWith(t, foreign, baseDir, "committed", "COOKIE-old")
	sealProfileAt(t, cur, stagedPath(storePath(baseDir, "committed")), "committed", "COOKIE-new")
	// Uncommitted: blob under the current key, staged copy under another key.
	sealProfileWith(t, cur, baseDir, "uncommitted", "COOKIE-cur")
	sealProfileAt(t, foreign, stagedPath(storePath(baseDir, "uncommitted")), "uncommitted", "COOKIE-orphan")
	cur.Lock()
	foreign.Lock()

	if got := readCookie(t, baseDir, "committed", rekeyStrong); got != "COOKIE-new" {
		t.Fatalf("committed staged copy not used: got %q", got)
	}
	if got := readCookie(t, baseDir, "uncommitted", rekeyStrong); got != "COOKIE-cur" {
		t.Fatalf("uncommitted staged copy used: got %q", got)
	}
	for _, n := range []string{"committed", "uncommitted"} {
		if _, err := os.Stat(stagedPath(storePath(baseDir, n))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: staged copy left after settling: %v", n, err)
		}
	}
}

// TestResetRemovesStagedCopy: a reset profile must not come back from a staged
// copy on its next open.
func TestResetRemovesStagedCopy(t *testing.T) {
	baseDir := t.TempDir()
	sp := storePath(baseDir, "gone")
	for _, p := range []string{sp, stagedPath(sp)} {
		if err := writeFileAtomic(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Reset(baseDir, "gone"); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if _, err := os.Stat(stagedPath(sp)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged copy survived Reset: %v", err)
	}
}
