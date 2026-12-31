package botprofile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/botprobe"
	"github.com/aceteam-ai/citadel-cli/internal/cobrowseprofile"
)

// This file is the node half of the legacy import (slice C9 of
// aceteam-ai/citadel-cli#1757). Before the bot store, the host meeting bot used
// one shared plaintext Chromium profile (platform's meeting-profile dir under
// the invoker's config dir). C9 seals that profile into the bot store under the
// identity the platform binds it to, probes the sealed copy, and deletes the
// plaintext dir only after the probe says signed_in (decision D5, one way).
//
// The steps, and which code owns each:
//
//  1. InspectLegacy reports whether a seeded legacy profile exists. Its result
//     is a state word only: no path, account name or cookie leaves the node.
//  2. The platform binds that profile to one identity row and releases the
//     AceTeam share for it; the caller opens the identity's handle through
//     OpenFor (the gate decides whether it may).
//  3. ImportLegacy seals the plaintext dir into that handle. It refuses to
//     replace a sealed profile the identity already has.
//  4. A bot_probe session runs the sealed copy (botprobe.Check).
//  5. LegacyImport.Retire deletes the plaintext dir, and only on a Google
//     signed_in verdict taken after the import. Any other verdict keeps it, so
//     an admin who has to sign in again loses nothing.
//
// Nothing here resolves the legacy dir, opens the store or runs a probe: the
// caller passes the dir and the handle, as with the rest of this package.

// LegacyState is what InspectLegacy reports about the legacy profile dir.
type LegacyState string

const (
	// LegacyAbsent: no legacy dir.
	LegacyAbsent LegacyState = "absent"
	// LegacyEmpty: the dir exists but a browser never wrote a profile into it.
	// The host meeting bot creates the dir on every start, seeded or not.
	LegacyEmpty LegacyState = "empty"
	// LegacyPresent: a browser has written a profile here, so it may hold a
	// signed-in bot session worth importing.
	LegacyPresent LegacyState = "present"
)

// legacyMarker is the file every Chromium profile dir gets once a browser has
// run against it. Its presence is what separates a seeded dir from the empty
// one the host meeting bot creates.
const legacyMarker = "Local State"

// legacyInUseNames are the files Chromium holds while a browser has the
// profile open. A stale one after a crash also refuses; that errs on keeping
// the plaintext rather than sealing or deleting a profile a browser may be
// writing.
var legacyInUseNames = []string{"SingletonLock", "SingletonSocket", "SingletonCookie"}

// Errors. None carries a path, an account name or key material.
var (
	ErrLegacyAbsent       = errors.New("botprofile: no seeded legacy meeting profile to import")
	ErrLegacyUnsafe       = errors.New("botprofile: legacy meeting profile is not a private directory owned by the running user")
	ErrLegacyInUse        = errors.New("botprofile: legacy meeting profile is open in a browser")
	ErrLegacyTargetExists = errors.New("botprofile: identity already has a sealed profile; the legacy profile is not imported over it")
	ErrLegacyNotImported  = errors.New("botprofile: legacy meeting profile was not imported")
	ErrLegacyNotRetired   = errors.New("botprofile: legacy meeting profile kept: the sealed copy has no signed_in verdict since the import")
	ErrLegacyChanged      = errors.New("botprofile: legacy meeting profile dir changed since the import; not deleting it")
)

// InspectLegacy reports the state of the legacy profile dir. A symlink, a
// non-directory or a dir another user can reach is an error, never "present":
// the import will not read it.
func InspectLegacy(dir string) (LegacyState, error) {
	if dir == "" {
		return LegacyAbsent, nil
	}
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return LegacyAbsent, nil
	}
	if err != nil {
		return "", fmt.Errorf("botprofile: inspect legacy meeting profile: %w", err)
	}
	if err := checkLegacyDir(fi); err != nil {
		return "", err
	}
	mfi, err := os.Lstat(filepath.Join(dir, legacyMarker))
	if errors.Is(err, os.ErrNotExist) {
		return LegacyEmpty, nil
	}
	if err != nil {
		return "", fmt.Errorf("botprofile: inspect legacy meeting profile: %w", err)
	}
	if !mfi.Mode().IsRegular() {
		return "", ErrLegacyUnsafe
	}
	return LegacyPresent, nil
}

// LegacyImport is a sealed legacy profile awaiting its probe verdict. Only
// ImportLegacy builds one.
type LegacyImport struct {
	dir        string
	dirInfo    os.FileInfo
	blob       string
	importedAt time.Time
}

// ImportLegacy seals the legacy profile in dir into h, the handle of the
// identity the platform bound it to (opened through OpenFor). It refuses a dir
// that is not a seeded, private, closed profile, and refuses when the identity
// already has a sealed profile, so a profile signed in through the bot store is
// never replaced by the old one. The plaintext dir is left in place; Retire
// removes it after a signed_in verdict.
func ImportLegacy(h *cobrowseprofile.Handle, dir string) (*LegacyImport, error) {
	return importLegacy(h, dir, time.Now)
}

func importLegacy(h *cobrowseprofile.Handle, dir string, now func() time.Time) (*LegacyImport, error) {
	if h == nil {
		return nil, ErrLegacyNotImported
	}
	state, err := InspectLegacy(dir)
	if err != nil {
		return nil, err
	}
	if state != LegacyPresent {
		return nil, ErrLegacyAbsent
	}
	if err := legacyInUse(dir); err != nil {
		return nil, err
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("botprofile: inspect legacy meeting profile: %w", err)
	}
	// The handle holds the identity's single-session lock, so no other sealer
	// can create the blob between this check and Persist.
	blob := h.ProfileIdentity()
	if _, err := os.Lstat(blob); err == nil {
		return nil, ErrLegacyTargetExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("botprofile: inspect sealed profile: %w", err)
	}
	importedAt := now().UTC()
	if err := h.Persist(dir); err != nil {
		return nil, err
	}
	return &LegacyImport{dir: dir, dirInfo: dirInfo, blob: blob, importedAt: importedAt}, nil
}

// ImportedAt is when the legacy profile was sealed. A probe verdict checked
// before it says nothing about the sealed copy.
func (li *LegacyImport) ImportedAt() time.Time {
	if li == nil {
		return time.Time{}
	}
	return li.importedAt
}

// Retire deletes the legacy plaintext dir, and only when v is a Google
// signed_in verdict checked at or after the import and the sealed copy is still
// in the store. The legacy profile was only ever a Google account (the host
// Teams flow refused a signed-in Microsoft profile), so any other provider is
// not evidence about it. Every refusal keeps the dir and is safe to retry with
// a later verdict. The dir must still be the same directory that was sealed.
func (li *LegacyImport) Retire(v botprobe.Verdict) error {
	if li == nil {
		return ErrLegacyNotImported
	}
	if v.Provider != botprobe.ProviderGoogle || v.State != botprobe.StateSignedIn || v.CheckedAt.Before(li.importedAt) {
		return ErrLegacyNotRetired
	}
	if bfi, err := os.Lstat(li.blob); err != nil || !bfi.Mode().IsRegular() {
		return ErrLegacyNotImported
	}
	fi, err := os.Lstat(li.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil // already gone
	}
	if err != nil {
		return fmt.Errorf("botprofile: inspect legacy meeting profile: %w", err)
	}
	if !os.SameFile(fi, li.dirInfo) {
		return ErrLegacyChanged
	}
	if err := checkLegacyDir(fi); err != nil {
		return err
	}
	if err := legacyInUse(li.dir); err != nil {
		return err
	}
	if err := os.RemoveAll(li.dir); err != nil {
		return fmt.Errorf("botprofile: remove legacy meeting profile: %w", err)
	}
	return nil
}

func legacyInUse(dir string) error {
	for _, name := range legacyInUseNames {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return ErrLegacyInUse
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("botprofile: inspect legacy meeting profile: %w", err)
		}
	}
	return nil
}
