//go:build !windows

package botprofile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/botprobe"
)

// seededLegacy builds a legacy profile dir the way the host meeting bot leaves
// it after a browser ran: 0700, a Local State marker and a cookie jar.
func seededLegacy(t *testing.T, cookie string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "meeting-profile")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, legacyMarker), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Cookies"), []byte(cookie), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func signedIn(at time.Time) botprobe.Verdict {
	return botprobe.Verdict{Provider: botprobe.ProviderGoogle, State: botprobe.StateSignedIn, CheckedAt: at}
}

// importFor opens idA's handle and imports dir into it, closing the handle.
func importFor(t *testing.T, store, dir string, sp ShareProvider) (*LegacyImport, error) {
	t.Helper()
	h, err := openForTest(t, context.Background(), store, idA, sp, 120)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer h.Close()
	return ImportLegacy(h, dir)
}

func TestInspectLegacyStates(t *testing.T) {
	root := t.TempDir()
	if s, err := InspectLegacy(filepath.Join(root, "missing")); err != nil || s != LegacyAbsent {
		t.Fatalf("missing: %q %v", s, err)
	}
	if s, err := InspectLegacy(""); err != nil || s != LegacyAbsent {
		t.Fatalf("unset: %q %v", s, err)
	}
	empty := filepath.Join(root, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	if s, err := InspectLegacy(empty); err != nil || s != LegacyEmpty {
		t.Fatalf("empty: %q %v", s, err)
	}
	if s, err := InspectLegacy(seededLegacy(t, "c")); err != nil || s != LegacyPresent {
		t.Fatalf("seeded: %q %v", s, err)
	}
}

func TestInspectLegacyRefusesUnsafeDirs(t *testing.T) {
	loose := seededLegacy(t, "c")
	if err := os.Chmod(loose, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectLegacy(loose); !errors.Is(err, ErrLegacyUnsafe) {
		t.Fatalf("group-readable dir: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(seededLegacy(t, "c"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectLegacy(link); !errors.Is(err, ErrLegacyUnsafe) {
		t.Fatalf("symlinked dir: %v", err)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectLegacy(file); !errors.Is(err, ErrLegacyUnsafe) {
		t.Fatalf("regular file: %v", err)
	}
}

func TestImportLegacySealsThenRetireDeletesOnSignedIn(t *testing.T) {
	store := t.TempDir()
	sp := providerFor(idA)
	legacy := seededLegacy(t, "legacy-cookie-jar")

	li, err := importFor(t, store, legacy, sp)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	// The plaintext stays until a verdict arrives.
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("legacy removed before the probe: %v", err)
	}
	blob, err := os.ReadFile(filepath.Join(Dir(store), idA.ProfileName()+".enc"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), "legacy-cookie-jar") {
		t.Fatal("plaintext in the sealed blob")
	}
	if got, err := materialize(t, store, idA, sp, 120); err != nil || got != "legacy-cookie-jar" {
		t.Fatalf("sealed copy: %q %v", got, err)
	}

	if err := li.Retire(signedIn(li.ImportedAt().Add(time.Second))); err != nil {
		t.Fatalf("retire: %v", err)
	}
	if _, err := os.Lstat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy dir still present: %v", err)
	}
	// Retiring again is a no-op.
	if err := li.Retire(signedIn(li.ImportedAt())); err != nil {
		t.Fatalf("second retire: %v", err)
	}
}

func TestRetireKeepsPlaintextWithoutSignedInVerdict(t *testing.T) {
	store := t.TempDir()
	legacy := seededLegacy(t, "c")
	li, err := importFor(t, store, legacy, providerFor(idA))
	if err != nil {
		t.Fatal(err)
	}
	at := li.ImportedAt().Add(time.Second)
	for name, v := range map[string]botprobe.Verdict{
		"signed_out": {Provider: botprobe.ProviderGoogle, State: botprobe.StateSignedOut, CheckedAt: at},
		"unknown":    {Provider: botprobe.ProviderGoogle, State: botprobe.StateUnknown, CheckedAt: at},
		"microsoft":  {Provider: botprobe.ProviderMicrosoft, State: botprobe.StateSignedIn, CheckedAt: at},
		"stale":      signedIn(li.ImportedAt().Add(-time.Second)),
		"zero":       {},
	} {
		if err := li.Retire(v); !errors.Is(err, ErrLegacyNotRetired) {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(legacy, "Cookies")); err != nil {
			t.Fatalf("%s: plaintext removed: %v", name, err)
		}
	}
	var nilImport *LegacyImport
	if err := nilImport.Retire(signedIn(time.Now())); !errors.Is(err, ErrLegacyNotImported) {
		t.Fatalf("nil import: %v", err)
	}
}

func TestImportLegacyRefusesExistingSealedProfile(t *testing.T) {
	store := t.TempDir()
	sp := providerFor(idA)
	seal(t, store, idA, sp, 120, "signed-in-through-the-store")
	legacy := seededLegacy(t, "old")
	if _, err := importFor(t, store, legacy, sp); !errors.Is(err, ErrLegacyTargetExists) {
		t.Fatalf("import over an existing profile: %v", err)
	}
	if got, err := materialize(t, store, idA, sp, 120); err != nil || got != "signed-in-through-the-store" {
		t.Fatalf("existing profile replaced: %q %v", got, err)
	}
}

func TestImportLegacyRefusals(t *testing.T) {
	sp := providerFor(idA)

	empty := filepath.Join(t.TempDir(), "meeting-profile")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := importFor(t, t.TempDir(), empty, sp); !errors.Is(err, ErrLegacyAbsent) {
		t.Fatalf("empty dir: %v", err)
	}

	inUse := seededLegacy(t, "c")
	if err := os.Symlink("host-1234", filepath.Join(inUse, "SingletonLock")); err != nil {
		t.Fatal(err)
	}
	store := t.TempDir()
	if _, err := importFor(t, store, inUse, sp); !errors.Is(err, ErrLegacyInUse) {
		t.Fatalf("open profile: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(Dir(store), idA.ProfileName()+".enc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused import sealed something: %v", err)
	}

	if _, err := ImportLegacy(nil, seededLegacy(t, "c")); !errors.Is(err, ErrLegacyNotImported) {
		t.Fatalf("nil handle: %v", err)
	}
}

func TestRetireRefusesReplacedOrReopenedDir(t *testing.T) {
	store := t.TempDir()
	legacy := seededLegacy(t, "c")
	li, err := importFor(t, store, legacy, providerFor(idA))
	if err != nil {
		t.Fatal(err)
	}
	v := signedIn(li.ImportedAt().Add(time.Second))

	// A browser opened the profile after the import.
	lock := filepath.Join(legacy, "SingletonLock")
	if err := os.Symlink("host-1", lock); err != nil {
		t.Fatal(err)
	}
	if err := li.Retire(v); !errors.Is(err, ErrLegacyInUse) {
		t.Fatalf("in use: %v", err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	// The dir was swapped for another one at the same path.
	if err := os.Rename(legacy, legacy+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := li.Retire(v); !errors.Is(err, ErrLegacyChanged) {
		t.Fatalf("swapped dir: %v", err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("swapped dir removed: %v", err)
	}
}

func TestRetireRefusesWhenSealedCopyIsGone(t *testing.T) {
	store := t.TempDir()
	legacy := seededLegacy(t, "c")
	li, err := importFor(t, store, legacy, providerFor(idA))
	if err != nil {
		t.Fatal(err)
	}
	if err := Reset(store, idA); err != nil {
		t.Fatal(err)
	}
	if err := li.Retire(signedIn(li.ImportedAt().Add(time.Second))); !errors.Is(err, ErrLegacyNotImported) {
		t.Fatalf("retire without a sealed copy: %v", err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("plaintext removed: %v", err)
	}
}

func TestLegacyErrorsNameNoPath(t *testing.T) {
	for _, err := range []error{ErrLegacyAbsent, ErrLegacyUnsafe, ErrLegacyInUse, ErrLegacyTargetExists, ErrLegacyNotImported, ErrLegacyNotRetired, ErrLegacyChanged} {
		if strings.Contains(err.Error(), "/") {
			t.Fatalf("error names a path: %q", err)
		}
	}
}
