package cobrowseprofile

import (
	"errors"
	"fmt"
	"os"

	"github.com/aceteam-ai/citadel-cli/internal/nodevault"
)

// stagedFileExt is appended to a blob's path for its re-keyed copy while the
// vault key is being replaced (#1649). The vault header write is the commit
// point: a staged copy that opens under the vault's current key was committed
// and replaces the blob; one that does not was never committed and is removed.
// The new key is random, so a staged copy can never open under the old key.
const stagedFileExt = ".rekey"

func stagedPath(storePath string) string { return storePath + stagedFileExt }

// ErrRekeyPending is returned by RotateSecret when the new secret and key are in
// force but some profiles could not be switched to their re-keyed copy. Nothing
// is lost: each one finishes the switch the next time it is opened.
var ErrRekeyPending = errors.New("cobrowseprofile: secret changed; some saved profiles finish re-keying the next time they are opened")

// RotateSecret changes the secret of the vault in baseDir from current to next.
//
// When current is strong enough to protect data at rest, the vault key is only
// re-wrapped (nodevault.Vault.ChangePIN). When it is not, the key itself may
// already be exposed: anyone with an old copy of the vault header and pepper
// can brute-force a short secret offline. Then a new key is generated and every
// saved profile in baseDir is re-sealed under it (nodevault.Vault.ChangePINRekey),
// so old copies of the vault open nothing sealed from now on. The rotation takes
// every profile's lock first and refuses with ErrProfilesInUse while one is
// open. A profile that does not open under the current key refuses the whole
// rotation and nothing changes; reset that profile to continue.
//
// The caller validates next for its own purpose (at-rest grade or not).
func RotateSecret(baseDir, current, next string, policy nodevault.Policy, ackDataLoss bool) error {
	v := nodevault.Open(baseDir)
	if !ackDataLoss {
		return nodevault.ErrAckRequired
	}
	if nodevault.MeetsAtRest(current, policy) {
		return v.ChangePIN(current, next, policy, ackDataLoss)
	}

	s := &Store{dir: baseDir}
	names, err := s.namesWith(profileFileExt, profileFileExt+lockFileExt)
	if err != nil {
		return err
	}
	var held []string
	defer func() {
		for _, sp := range held {
			releaseProfileLock(sp)
		}
	}()
	for _, n := range names {
		sp := storePath(baseDir, n)
		if err := acquireProfileLock(sp); err != nil {
			if errors.Is(err, ErrProfileBusy) {
				return ErrProfilesInUse
			}
			return err
		}
		held = append(held, sp)
	}

	var staged []string
	discard := func() {
		for _, p := range staged {
			_ = os.Remove(stagedPath(p))
		}
		staged = nil
	}
	reseal := func(old, nx *nodevault.Session) error {
		for _, n := range names {
			sp := storePath(baseDir, n)
			ok, err := resealProfile(sp, contextPrefix+n, old, nx)
			if err != nil {
				discard()
				return fmt.Errorf("cobrowseprofile: re-key profile %s: %w", n, err)
			}
			if ok {
				staged = append(staged, sp)
			}
		}
		return nil
	}
	if err := v.ChangePINRekey(current, next, policy, ackDataLoss, reseal); err != nil {
		discard()
		return err
	}
	pending := false
	for _, sp := range staged {
		if err := os.Rename(stagedPath(sp), sp); err != nil {
			pending = true
		}
	}
	if pending {
		return ErrRekeyPending
	}
	return nil
}

// resealProfile writes the blob at sp, opened with old, re-sealed under next to
// its staged path. It first settles any staged copy left by an interrupted
// earlier re-key. It reports false when there is no blob (a profile not yet
// saved).
func resealProfile(sp, context string, old, next Sealer) (bool, error) {
	if err := settleStaged(sp, context, old); err != nil {
		return false, err
	}
	blob, err := readSealedBlob(sp)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read store: %w", err)
	}
	plain, err := old.Unseal(context, blob)
	if err != nil {
		return false, fmt.Errorf("unseal profile: %w", err)
	}
	defer zero(plain)
	sealed, err := next.Seal(context, plain)
	if err != nil {
		return false, fmt.Errorf("seal profile: %w", err)
	}
	if int64(len(sealed)) > maxSealedBlobBytes {
		return false, ErrProfileTooLarge
	}
	if err := writeFileAtomic(stagedPath(sp), sealed, 0o600); err != nil {
		return false, fmt.Errorf("write re-keyed profile: %w", err)
	}
	return true, nil
}

// settleStaged resolves a staged copy of the blob at sp with the vault's current
// key: one that opens was committed and replaces the blob, one that does not was
// never committed and is removed. The caller holds the profile lock. A staged
// copy that cannot be read, or a locked session, is an error and changes
// nothing.
func settleStaged(sp, context string, current Sealer) error {
	stp := stagedPath(sp)
	blob, err := readSealedBlob(stp)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cobrowseprofile: read re-keyed profile: %w", err)
	}
	plain, err := current.Unseal(context, blob)
	if errors.Is(err, nodevault.ErrLocked) {
		return err
	}
	if err != nil {
		if rmErr := os.Remove(stp); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("cobrowseprofile: discard uncommitted re-keyed profile: %w", rmErr)
		}
		return nil
	}
	zero(plain)
	if err := os.Rename(stp, sp); err != nil {
		return fmt.Errorf("cobrowseprofile: finish re-keyed profile: %w", err)
	}
	return nil
}

// removeStaged deletes any staged copy of the blob at sp, so a reset or
// forgotten profile cannot be brought back by a later settleStaged.
func removeStaged(sp string) error {
	if err := os.Remove(stagedPath(sp)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
