//go:build linux

package declaredsession

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type containerReadTestPeer struct {
	*fakeManagerPeer
	metadata        InputObservation
	snapshot        ScreenSnapshot
	err             error
	inputs, screens int
}

func TestContainerReadsCorrelateEveryStoredHelloAndLiveIdentityField(t *testing.T) {
	saved, hello, _ := managerRecordFixture()
	saved.Holder.PID, hello.Holder.PID = 1, 1
	saved.Scope, hello.Scope = ScopeIdentity{Manager: "container", ControlGroup: "/fixture"}, ScopeIdentity{Manager: "container", ControlGroup: "/fixture"}
	saved.Guarantee = ContainerGuarantee
	if !sameContainerReadRecord(saved, hello, saved) {
		t.Fatal("matching container record refused")
	}
	for _, mutate := range []func(*State, *Hello, *State){
		func(_ *State, h *Hello, _ *State) { h.Name = "different" },
		func(_ *State, _ *Hello, l *State) { l.Name = "different" },
		func(_ *State, h *Hello, _ *State) { h.Incarnation = strings.Repeat("c", 32) },
		func(_ *State, _ *Hello, l *State) { l.Incarnation = strings.Repeat("c", 32) },
		func(s *State, h *Hello, l *State) { s.Holder.PID = 2; h.Holder.PID = 2; l.Holder.PID = 2 },
		func(s *State, h *Hello, l *State) { s.Holder.UID = 0; h.Holder.UID = 0; l.Holder.UID = 0 },
		func(_ *State, h *Hello, _ *State) { h.Holder.StartTicks++ },
		func(_ *State, _ *Hello, l *State) { l.Scope.ControlGroup = "/different" },
		func(s *State, h *Hello, l *State) {
			s.Scope.Manager = "user"
			h.Scope.Manager = "user"
			l.Scope.Manager = "user"
		},
		func(_ *State, _ *Hello, l *State) { l.ProtocolVersion++ },
		func(_ *State, h *Hello, _ *State) { h.ProtocolVersion++ },
		func(_ *State, h *Hello, _ *State) { h.BinaryVersion = "different" },
		func(_ *State, _ *Hello, l *State) { l.DeclarationRevision = digest([]byte("different")) },
		func(_ *State, _ *Hello, l *State) { l.Guarantee = "verified_user_scope" },
	} {
		s, h, l := saved, hello, saved
		mutate(&s, &h, &l)
		if sameContainerReadRecord(s, h, l) {
			t.Fatal("mismatched container read identity accepted")
		}
	}
}

func (p *containerReadTestPeer) InputStatus(context.Context) (InputObservation, error) {
	p.inputs++
	return p.metadata, p.err
}
func (p *containerReadTestPeer) Screen(context.Context) (ScreenSnapshot, error) {
	p.screens++
	return p.snapshot, p.err
}

func TestContainerReadsRequireEnginePeerCurrentRenderedRecordAndReadPolicy(t *testing.T) {
	for _, screen := range []bool{false, true} {
		for _, mode := range []string{"valid", "engine refusal", "live scope", "live holder", "live guarantee", "drift", "version", "stopping", "policy deny", "old holder", "generation", "stale"} {
			t.Run(mode+map[bool]string{false: "/status", true: "/screen"}[screen], func(t *testing.T) {
				_, session := fixtureStore(t)
				state, hello, _ := managerRecordFixture()
				state.Holder.PID, hello.Holder.PID = 1, 1
				state.Scope, hello.Scope = ScopeIdentity{Manager: "container", ControlGroup: "/fixture"}, ScopeIdentity{Manager: "container", ControlGroup: "/fixture"}
				state.Guarantee, state.ChildGeneration, hello.ChildGeneration = ContainerGuarantee, 7, 7
				if session.WriteState(state) != nil {
					t.Fatal("fixture state write failed")
				}
				declaration := defaultDeclaration()
				declaration.Name, declaration.Revision, declaration.Harness = state.Name, state.DeclarationRevision, "codex"
				declaration.Cwd, declaration.Command = ContainerWorkRoot+"/fixture", []string{"codex"}
				declaration.Attach.Local = "readonly"
				declaration.Runtime = &RuntimeSpec{Kind: "container", Image: ContainerImagePrefix + "session:fixture"}
				at := time.Now().UTC().Add(-time.Second)
				input := InputObservation{Incarnation: state.Incarnation, ChildGeneration: 7, ObservedAt: at, InputState: "draft", DraftSince: &at, LastControllerInput: &at, UnconfirmedInputBytes: 4}
				peer := &containerReadTestPeer{fakeManagerPeer: &fakeManagerPeer{hello: hello, state: state}, metadata: input, snapshot: ScreenSnapshot{Input: input, Text: "synthetic-local-screen"}}
				version := state.BinaryVersion
				switch mode {
				case "live scope":
					peer.state.Scope.ControlGroup = "/different"
				case "live holder":
					peer.state.Holder.StartTicks++
				case "live guarantee":
					peer.state.Guarantee = "verified_user_scope"
				case "drift":
					declaration.Revision = digest([]byte("current-rendered"))
				case "version":
					version = "current-version"
				case "stopping":
					if session.WriteStopMarker(StopMarker{Version: 1, Name: state.Name, Incarnation: state.Incarnation, DeclarationRevision: state.DeclarationRevision, StoppedAt: time.Now().UTC()}) != nil {
						t.Fatal("fixture marker write failed")
					}
				case "policy deny":
					declaration.Attach.Local = "deny"
				case "old holder":
					peer.err = ErrProtocol
				case "generation":
					peer.metadata.ChildGeneration++
					peer.snapshot.Input.ChildGeneration++
				case "stale":
					peer.metadata.ObservedAt = time.Now().Add(-time.Hour)
					peer.snapshot.Input.ObservedAt = peer.metadata.ObservedAt
				}
				verified := 0
				verify := func(_ context.Context, name, inc string, pid int) error {
					verified++
					if name != state.Name || inc != state.Incarnation || pid != 123 || mode == "engine refusal" {
						return ErrPeer
					}
					return nil
				}
				dial := func(ctx context.Context, _ *SessionStore, v ContainerVerifier) (managerPeer, error) {
					if err := v(ctx, state.Name, state.Incarnation, 123); err != nil {
						return nil, err
					}
					return peer, nil
				}
				if screen {
					value, err := readContainerScreen(context.Background(), session, declaration, version, verify, dial)
					if mode == "valid" {
						if err != nil || value.Text != peer.snapshot.Text {
							t.Fatal("current verified screen unavailable")
						}
					} else if err == nil || value.Text != "" {
						t.Fatal("refused container read exposed text")
					}
				} else {
					value, err := readContainerStatus(context.Background(), session, declaration, version, verify, dial)
					identityFailure := mode == "engine refusal" || mode == "live scope" || mode == "live holder" || mode == "live guarantee"
					if identityFailure {
						if err == nil || value.InputState != "unknown" {
							t.Fatal("container live identity refusal lost")
						}
					} else if err != nil || (mode == "valid" && value.InputState != "draft") || (mode != "valid" && value.InputState != "unknown") {
						t.Fatal("optional evidence changed lifecycle status or retained invalid input state")
					}
					encoded, _ := json.Marshal(value)
					if strings.Contains(string(encoded), "synthetic-local-screen") {
						t.Fatal("screen text entered metadata status")
					}
				}
				if mode == "policy deny" && screen {
					if verified != 0 {
						t.Fatal("denied screen read reached engine")
					}
				} else if verified != 1 {
					t.Fatal("read omitted independent engine/peer verification")
				}
				if (mode == "engine refusal" || mode == "live scope" || mode == "live holder" || mode == "live guarantee" || mode == "drift" || mode == "version" || mode == "stopping" || mode == "policy deny") && (peer.inputs != 0 || peer.screens != 0) {
					t.Fatal("optional read preceded identity/current-record/policy checks")
				}
				if peer.inputs > 0 && peer.screens > 0 {
					t.Fatal("metadata read also requested sensitive screen")
				}
				saved, present, err := session.ReadState()
				if err != nil || !present || saved != state {
					t.Fatal("read changed persisted lifecycle record")
				}
			})
		}
	}
}
