package cmd

import (
	"errors"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nodevault"
)

// TestRotateMasterPINRekeysOnlyOffAWeakPIN pins which rotations replace the
// vault key (#1649): one off a short PIN does, one off a passphrase re-wraps.
// It runs against a temp dir, never the resolved node config dir.
func TestRotateMasterPINRekeysOnlyOffAWeakPIN(t *testing.T) {
	const weak, strong, stronger = "654321", "harbor violet tundra mosaic", "lantern orbit pebble saffron"
	dir := t.TempDir()
	policy := nodevault.DefaultPolicy()
	if err := nodevault.Open(dir).SetPIN(weak, policy, true); err != nil {
		t.Fatalf("SetPIN: %v", err)
	}

	if _, _, err := rotateMasterPIN(dir, "111111", strong, policy); !errors.Is(err, nodevault.ErrWrongPIN) {
		t.Fatalf("wrong current PIN = %v, want ErrWrongPIN", err)
	}
	rekeyed, pending, err := rotateMasterPIN(dir, weak, strong, policy)
	if err != nil || !rekeyed || pending {
		t.Fatalf("weak to strong = (rekeyed %v, pending %v, %v), want a clean re-key", rekeyed, pending, err)
	}
	rekeyed, _, err = rotateMasterPIN(dir, strong, stronger, policy)
	if err != nil || rekeyed {
		t.Fatalf("strong to strong = (rekeyed %v, %v), want a re-wrap", rekeyed, err)
	}
	if err := nodevault.Open(dir).VerifyPIN(stronger); err != nil {
		t.Fatalf("final secret does not open the vault: %v", err)
	}
}
