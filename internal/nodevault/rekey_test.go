package nodevault

import (
	"errors"
	"os"
	"testing"
)

const rekeyStrong = "lantern orbit pebble saffron"

// TestChangePINRekeyReplacesDEK is #1649's acceptance: after a rotation off a
// short PIN, an attacker holding the OLD header and the pepper who recovers the
// old PIN opens nothing sealed under the new key. Mutation check: re-wrapping
// the old DEK (ChangePIN's behavior) lets the old session unseal the re-sealed
// data and this fails.
func TestChangePINRekeyReplacesDEK(t *testing.T) {
	v := newTestVault(t)
	mustSet(t, v, "654321")
	oldHeader, err := os.ReadFile(v.headerPath())
	if err != nil {
		t.Fatal(err)
	}

	sess, err := v.Unlock("654321")
	if err != nil {
		t.Fatal(err)
	}
	original, err := sess.Seal("ctx", []byte("profile"))
	sess.Lock()
	if err != nil {
		t.Fatal(err)
	}

	var resealed []byte
	err = v.ChangePINRekey("654321", rekeyStrong, DefaultPolicy(), true, func(old, next *Session) error {
		plain, err := old.Unseal("ctx", original)
		if err != nil {
			return err
		}
		resealed, err = next.Seal("ctx", plain)
		return err
	})
	if err != nil {
		t.Fatalf("ChangePINRekey: %v", err)
	}

	cur, err := v.Unlock(rekeyStrong)
	if err != nil {
		t.Fatalf("Unlock new secret: %v", err)
	}
	defer cur.Lock()
	if got, err := cur.Unseal("ctx", resealed); err != nil || string(got) != "profile" {
		t.Fatalf("new key cannot open re-sealed data: %q, %v", got, err)
	}
	if _, err := cur.Unseal("ctx", original); err == nil {
		t.Fatal("new key opens data sealed under the old key: the DEK was not replaced")
	}
	if !v.Status().MeetsThreshold {
		t.Fatal("header does not record the new secret's strength")
	}

	// The offline attacker: old header, same pepper, old PIN.
	if err := os.WriteFile(v.headerPath(), oldHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	stale, err := v.Unlock("654321")
	if err != nil {
		t.Fatalf("Unlock old header copy: %v", err)
	}
	defer stale.Lock()
	if _, err := stale.Unseal("ctx", resealed); err == nil {
		t.Fatal("old header copy and old PIN open data sealed after the rotation")
	}
}

// TestChangePINRekeyResealErrorKeepsVault: a failed re-seal commits nothing,
// so the old secret still opens the vault and the new one does not.
func TestChangePINRekeyResealErrorKeepsVault(t *testing.T) {
	v := newTestVault(t)
	mustSet(t, v, "654321")
	boom := errors.New("boom")
	err := v.ChangePINRekey("654321", rekeyStrong, DefaultPolicy(), true, func(_, _ *Session) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("ChangePINRekey = %v, want the reseal error", err)
	}
	if err := v.VerifyPIN("654321"); err != nil {
		t.Fatalf("old PIN after failed rekey: %v", err)
	}
	if err := v.VerifyPIN(rekeyStrong); !errors.Is(err, ErrWrongPIN) {
		t.Fatalf("new secret after failed rekey = %v, want ErrWrongPIN", err)
	}
}

// TestChangePINRekeyWrongPINNeverReseals: the reseal step only ever sees a
// verified old key.
func TestChangePINRekeyWrongPINNeverReseals(t *testing.T) {
	v := newTestVault(t)
	mustSet(t, v, "654321")
	called := false
	err := v.ChangePINRekey("111111", rekeyStrong, DefaultPolicy(), true, func(_, _ *Session) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrWrongPIN) {
		t.Fatalf("ChangePINRekey wrong PIN = %v, want ErrWrongPIN", err)
	}
	if called {
		t.Fatal("reseal ran for a wrong PIN")
	}
	if err := v.ChangePINRekey("654321", rekeyStrong, DefaultPolicy(), false, func(_, _ *Session) error { return nil }); !errors.Is(err, ErrAckRequired) {
		t.Fatalf("ChangePINRekey without ack = %v, want ErrAckRequired", err)
	}
}
