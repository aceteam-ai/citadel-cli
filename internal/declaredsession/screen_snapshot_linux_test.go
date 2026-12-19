//go:build linux

package declaredsession

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/procscope"
)

type screenTestPeer struct {
	managerPeer
	snapshot ScreenSnapshot
	err      error
	calls    int
}

func (p *screenTestPeer) Screen(ctx context.Context) (ScreenSnapshot, error) {
	p.calls++
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > time.Second {
		return ScreenSnapshot{}, errors.New("unbounded fixture read")
	}
	return p.snapshot, p.err
}

func TestScreenSnapshotManagerRequiresExistingLiveProofAndExplicitRead(t *testing.T) {
	for _, mode := range []string{"valid", "old peer", "bad scope", "generation", "drift", "policy deny", "read failure", "stopping", "old version"} {
		t.Run(mode, func(t *testing.T) {
			store, session := fixtureStore(t)
			policy := "readonly"
			if mode == "policy deny" {
				policy = "deny"
			}
			config := []byte("sessions:\n  - name: fixture\n    harness: other\n    command: [fixture]\n    cwd: /tmp\n    attach:\n      local: " + policy + "\n")
			if os.WriteFile(filepath.Join(store.NodeDir(), "sessions.yaml"), config, 0600) != nil {
				t.Fatal("fixture config write failed")
			}
			configuration, err := store.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			declaration := configuration.Sessions[0]
			state, hello, observed := managerRecordFixture()
			state.DeclarationRevision, hello.DeclarationRevision = declaration.Revision, declaration.Revision
			state.ChildGeneration, hello.ChildGeneration = 7, 7
			if mode == "drift" {
				state.DeclarationRevision, hello.DeclarationRevision = digest([]byte("old-declaration")), digest([]byte("old-declaration"))
			}
			if session.WriteState(state) != nil {
				t.Fatal("fixture state write failed")
			}
			if mode == "stopping" && session.WriteStopMarker(StopMarker{Version: 1, Name: state.Name, Incarnation: state.Incarnation, DeclarationRevision: state.DeclarationRevision, StoppedAt: time.Now().UTC()}) != nil {
				t.Fatal("fixture stop marker write failed")
			}
			base := &fakeManagerPeer{hello: hello, state: state}
			peer := &screenTestPeer{managerPeer: base, snapshot: ScreenSnapshot{Input: InputObservation{Incarnation: state.Incarnation, ChildGeneration: 7, ObservedAt: time.Now().Add(-time.Second), InputState: "unknown"}, Text: "synthetic-local-screen"}}
			switch mode {
			case "bad scope":
				observed.Members = nil
			case "generation":
				peer.snapshot.Input.ChildGeneration++
			case "read failure":
				peer.err = ErrUnavailable
			}
			m := &Manager{store: store, version: state.BinaryVersion, ops: managerOps{
				inspect: func(context.Context, string) (procscope.Observation, error) { return observed, nil },
				socket:  func(*SessionStore) (managerSocket, error) { return managerSocket{Present: true}, nil },
				dial: func(context.Context, *SessionStore) (managerPeer, error) {
					if mode == "old peer" {
						return base, nil
					}
					return peer, nil
				},
			}}
			if mode == "old version" {
				m.version = "new-fixture-version"
			}
			value, err := m.Screen(context.Background(), "fixture")
			if mode == "valid" {
				if err != nil || value.Text != peer.snapshot.Text || peer.calls != 1 {
					t.Fatal("explicit manager screen read did not reach verified peer")
				}
			} else if err == nil || value.Text != "" {
				t.Fatal("manager refusal retained partial/stale sensitive text")
			}
			if oneOf(mode, "bad scope", "drift", "policy deny", "stopping", "old version") && peer.calls != 0 {
				t.Fatal("screen read preceded live identity or policy proof")
			}
			before := peer.calls
			_, _ = m.Status(context.Background(), "fixture")
			_, _, _ = m.observe(context.Background(), declaration, session)
			if peer.calls != before {
				t.Fatal("ordinary metadata or lifecycle read requested sensitive screen")
			}
		})
	}
}
