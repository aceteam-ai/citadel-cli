//go:build linux

package declaredsession

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/procscope"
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

func TestManagerDialWebBindsClientToWebChannel(t *testing.T) {
	store, session := fixtureStore(t)
	writeManagerDeclarationFixture(t, store)
	snapshot, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	state, hello, observation := managerRecordFixture()
	state.DeclarationRevision = snapshot.Sessions[0].Revision
	hello.DeclarationRevision = state.DeclarationRevision
	if err := session.WriteState(state); err != nil {
		t.Fatal(err)
	}
	encoded := &memoryConnection{input: bytes.NewReader(nil)}
	reply := frame("status")
	reply.State = &state
	if err := (&framedConn{conn: encoded}).write(context.Background(), reply); err != nil {
		t.Fatal(err)
	}
	connection := &memoryConnection{input: bytes.NewReader(append([]byte(nil), encoded.output.Bytes()...))}
	client := &Client{framed: &framedConn{conn: connection}, hello: hello}
	m := &Manager{store: store, ops: managerOps{
		attachDial: func(context.Context, *SessionStore) (*Client, error) { return client, nil },
		inspect:    func(context.Context, string) (procscope.Observation, error) { return observation, nil },
	}}
	got, err := m.DialWeb(context.Background(), "fixture")
	if err != nil || got != client || !got.web {
		t.Fatalf("web dial did not bind client: client=%v err=%v", got, err)
	}
	_ = got.Close()
}
