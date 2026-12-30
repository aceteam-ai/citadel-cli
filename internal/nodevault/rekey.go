package nodevault

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
)

// ChangePINRekey rotates the vault secret like ChangePIN, but replaces the DEK
// instead of re-wrapping it (#1649). Re-wrapping is not enough when the old
// secret was a short PIN: anyone holding an old copy of the header and the
// pepper can brute-force that PIN offline and recover the DEK, whatever the new
// secret is. A fresh DEK makes that old copy worthless for anything sealed
// after the change.
//
// reseal is called with a session for the old DEK and one for the new DEK,
// after the current secret is verified and BEFORE the new header is written.
// It must re-seal every piece of data the old DEK protects in a form the
// caller can recover from either side of a crash (the header write is the
// commit point). An error from reseal leaves the header untouched and is
// returned. reseal must not call back into v: the vault's KDF lock is held.
// Both sessions are locked when ChangePINRekey returns.
func (v *Vault) ChangePINRekey(oldPIN, newPIN string, policy Policy, ackDataLoss bool, reseal func(old, next *Session) error) error {
	if !ackDataLoss {
		return ErrAckRequired
	}
	if reseal == nil {
		return errors.New("nodevault: rekey needs a reseal step")
	}
	if err := policy.Validate(newPIN); err != nil {
		return err
	}

	v.kdfMu.Lock()
	defer v.kdfMu.Unlock()

	if err := v.checkLockedLocked(); err != nil {
		return err
	}
	h, oldDEK, err := v.unwrapLocked(oldPIN)
	if err != nil {
		if recordErr := v.recordFailureLocked(); recordErr != nil {
			return recordErr
		}
		return err
	}
	defer zero(oldDEK)
	if err := v.recordSuccessLocked(); err != nil {
		return err
	}

	pepper, err := v.loadPepper()
	if err != nil {
		return err
	}
	defer zero(pepper)

	newDEK := make([]byte, dekLen)
	if _, err := io.ReadFull(rand.Reader, newDEK); err != nil {
		return fmt.Errorf("nodevault: generate DEK: %w", err)
	}
	defer zero(newDEK)

	params := v.newParams()
	salt := make([]byte, saltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return fmt.Errorf("nodevault: generate salt: %w", err)
	}
	entry, err := wrapDEK(newPIN, pepper, salt, params, newDEK)
	if err != nil {
		return err
	}

	oldSess, nextSess := newSession(oldDEK), newSession(newDEK)
	defer oldSess.Lock()
	defer nextSess.Lock()
	if err := reseal(oldSess, nextSess); err != nil {
		return err
	}

	bits := estimateEntropyBits(newPIN)
	h.KDF = params
	h.Salt = b64(salt)
	h.Wraps = []wrapEntry{entry}
	h.EntropyBits = bits
	h.MeetsE2EThreshold = bits >= policy.E2EThresholdBits
	return writeHeaderAtomic(v.headerPath(), h)
}
