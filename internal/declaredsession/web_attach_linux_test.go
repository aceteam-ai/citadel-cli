//go:build linux

package declaredsession

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagerDialWebAppliesWebPolicyBeforeDialing(t *testing.T) {
	for _, tc := range []struct {
		web, local string
		denied     bool
	}{
		{"deny", "interactive", true},
		{"", "deny", false}, // omitted web policy is readonly; local deny does not apply
	} {
		store, _ := fixtureStore(t)
		raw := strings.Replace(fixtureConfig, "automated-citadel", "fixture", 1) + "    attach:\n      local: " + tc.local + "\n"
		if tc.web != "" {
			raw += "      web: " + tc.web + "\n"
		}
		if err := os.WriteFile(filepath.Join(store.NodeDir(), "sessions.yaml"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		dials := 0
		m := &Manager{store: store, ops: managerOps{
			attachDial: func(context.Context, *SessionStore) (*Client, error) {
				dials++
				return nil, ErrPeer
			},
		}}
		_, err := m.DialWeb(context.Background(), "fixture")
		if tc.denied {
			if !errors.Is(err, ErrAttachDenied) || dials != 0 {
				t.Fatalf("web deny dialed the holder: err=%v dials=%d", err, dials)
			}
			continue
		}
		if err == nil || errors.Is(err, ErrAttachDenied) {
			t.Fatalf("readonly web refused as denied or attached without a holder: %v", err)
		}
		if _, err := m.Dial(context.Background(), "fixture"); !errors.Is(err, ErrManager) {
			t.Fatal("local deny not applied to Dial")
		}
	}
}
