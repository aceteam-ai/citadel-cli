//go:build linux

package declaredsession

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/procscope"
)

func TestInputStatusManagerUsesVerifiedLivePeerWithoutChangingLifecycleReads(t *testing.T) {
	for _, mode := range []string{"valid", "old peer", "bad scope", "malformed", "stale generation"} {
		t.Run(mode, func(t *testing.T) {
			store, session := fixtureStore(t)
			config := []byte("sessions:\n  - name: fixture\n    harness: other\n    command: [fixture]\n    cwd: /tmp\n")
			if os.WriteFile(filepath.Join(store.NodeDir(), "sessions.yaml"), config, 0600) != nil {
				t.Fatal("fixture config write failed")
			}
			snapshot, err := store.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			declaration := snapshot.Sessions[0]
			state, hello, observed := managerRecordFixture()
			state.DeclarationRevision, hello.DeclarationRevision = declaration.Revision, declaration.Revision
			state.ChildGeneration, hello.ChildGeneration = 7, 7
			if session.WriteState(state) != nil {
				t.Fatal("fixture state write failed")
			}
			at := time.Now().UTC().Add(-time.Second)
			base := &fakeManagerPeer{hello: hello, state: state}
			peer := &inputStatusTestPeer{managerPeer: base, observation: InputObservation{Incarnation: state.Incarnation, ChildGeneration: 7, ObservedAt: at, InputState: "draft", DraftSince: &at, LastControllerInput: &at, UnconfirmedInputBytes: 4}}
			switch mode {
			case "bad scope":
				observed.Members = nil
			case "malformed":
				peer.observation.InputState = "invalid"
			case "stale generation":
				peer.observation.ChildGeneration++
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
			result, err := m.Status(context.Background(), "fixture")
			if mode == "bad scope" {
				if err == nil || result.Classification != "holder_lost" || result.InputState != "unknown" || peer.calls != 0 {
					t.Fatal("optional metadata bypassed the existing live-scope proof")
				}
				return
			}
			if err != nil || result.Classification != "running" || !base.closed {
				t.Fatal("optional evidence failure changed otherwise healthy lifecycle status")
			}
			want := "unknown"
			if mode == "valid" {
				want = "draft"
			}
			if result.InputState != want || (want == "draft" && (result.DraftSince == nil || result.InputObservedAt == nil)) {
				t.Fatal("manager did not project the current optional metadata")
			}
			before := peer.calls
			if _, _, err := m.observe(context.Background(), declaration, session); err != nil || peer.calls != before {
				t.Fatal("lifecycle/readiness observation began using the optional operation")
			}
			saved, present, err := session.ReadState()
			raw, marshalErr := json.Marshal(saved)
			if err != nil || !present || marshalErr != nil || bytes.Contains(raw, []byte("input_state")) || bytes.Contains(raw, []byte("draft_since")) {
				t.Fatal("input observation entered persistent lifecycle state")
			}
		})
	}
}
