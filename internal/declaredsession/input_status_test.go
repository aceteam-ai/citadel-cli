package declaredsession

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestInputStatusHolderIsLiveOnlyAndContainsNoScreenText(t *testing.T) {
	h := holderScreenFixture(t)
	holderFrame(t, h, "private-screen-fixture")
	observation := h.inputStatus()
	if observation.InputState != "draft" || !observation.valid(h.state.Incarnation, h.state.ChildGeneration, time.Now()) {
		t.Fatal("live recognized draft not reported")
	}
	raw, err := json.Marshal(observation)
	if err != nil || bytes.Contains(raw, []byte("private-screen-fixture")) || bytes.Contains(raw, []byte("text")) {
		t.Fatal("screen text entered metadata observation")
	}
	viewer := testViewer(strings.Repeat("a", 32), false)
	h.viewers[viewer.id], h.controller = viewer, viewer.id
	input := frame("input")
	input.Data = []byte("private-input-fixture")
	if reply := h.viewerOperation(holderRequest{viewer: viewer, frame: input}); reply.err != nil {
		t.Fatal("synthetic input refused")
	}
	observation = h.inputStatus()
	if observation.InputState != "draft" || observation.DraftSince == nil || observation.LastControllerInput == nil || observation.UnconfirmedInputBytes != uint64(len(input.Data)) {
		t.Fatal("live draft lost admitted-input timing")
	}
	// Existing status/hello/storage representations remain unchanged for older
	// strict v2 clients. Only the separately requested operation adds metadata.
	reply := make(chan holderReply, 1)
	h.request(holderRequest{frame: frame("status"), reply: reply})
	legacy := (<-reply).frame
	raw, err = json.Marshal([]any{legacy, h.state, h.hello()})
	if err != nil || bytes.Contains(raw, []byte("input_state")) || bytes.Contains(raw, []byte("draft_since")) || bytes.Contains(raw, input.Data) {
		t.Fatal("live input evidence entered legacy status or saved state")
	}
	h.retireObservation("fixture_retired")
	if got := h.inputStatus(); got.InputState != "unknown" || got.DraftSince != nil || got.LastControllerInput != nil || got.UnconfirmedInputBytes != 0 {
		t.Fatal("retired evidence remained live")
	}
}

func TestInputStatusOperationUsesIncarnationAndLocalReadPolicy(t *testing.T) {
	for _, policy := range []string{"interactive", "readonly", "deny", ""} {
		for _, current := range []bool{false, true} {
			h := holderScreenFixture(t)
			h.declaration.Attach.Local = policy
			request := frame("input_status")
			request.Incarnation = h.state.Incarnation
			if !current {
				request.Incarnation = strings.Repeat("c", 32)
			}
			replies := make(chan holderReply, 1)
			h.request(holderRequest{frame: request, reply: replies})
			reply := <-replies
			allowed := current && oneOf(policy, "interactive", "readonly")
			if allowed != (reply.err == nil && reply.frame.Op == "input_status" && reply.frame.InputObservation != nil) {
				t.Fatal("optional input read ignored local policy or incarnation")
			}
		}
	}
}

func TestInputStatusWireAllowsOnlyTheNewReadOperation(t *testing.T) {
	request := frame("input_status")
	request.Incarnation = strings.Repeat("a", 32)
	if !validClientFrame(request, false) || validClientFrame(request, true) {
		t.Fatal("optional operation attachment boundary changed")
	}
	for _, change := range []func(*wireFrame){
		func(f *wireFrame) { f.Incarnation = "" },
		func(f *wireFrame) { f.ReadOnly = true },
		func(f *wireFrame) { f.TakeControl = true },
		func(f *wireFrame) { f.Data = []byte("fixture") },
		func(f *wireFrame) { f.Cols = 80; f.Rows = 24 },
		func(f *wireFrame) { f.Sequence = 1 },
		func(f *wireFrame) { f.State = &State{} },
		func(f *wireFrame) { f.InputObservation = &InputObservation{} },
	} {
		candidate := request
		change(&candidate)
		if validClientFrame(candidate, false) {
			t.Fatal("new read operation accepted caller-supplied evidence or effects")
		}
	}
	for _, op := range []string{"status", "input", "attach", "stop"} {
		candidate := frame(op)
		candidate.InputObservation = &InputObservation{InputState: "empty"}
		if validClientFrame(candidate, false) || validClientFrame(candidate, true) {
			t.Fatal("client-supplied input observation accepted")
		}
	}
	for _, field := range []string{`"text":"private"`, `"screen":"private"`, `"Input_state":"empty"`, `"input_state":"draft","input_state":"empty"`} {
		raw := []byte(`{"version":2,"op":"input_status","input_observation":{` + field + `}}`)
		if _, err := decodeFrame(raw); err == nil {
			t.Fatal("raw/ambiguous metadata reply accepted")
		}
	}
}

func inputStatusClientFixture(t *testing.T, response wireFrame, hello Hello) (*Client, *memoryConnection) {
	t.Helper()
	wire := &memoryConnection{input: bytes.NewReader(nil)}
	if err := (&framedConn{conn: wire}).write(context.Background(), response); err != nil {
		t.Fatal(err)
	}
	conn := &memoryConnection{input: bytes.NewReader(wire.output.Bytes())}
	return &Client{framed: &framedConn{conn: conn}, hello: hello}, conn
}

func TestInputStatusClientBindsLiveMetadataAndDoesNotChangeLegacyFrames(t *testing.T) {
	hello := Hello{Incarnation: strings.Repeat("a", 32), ChildGeneration: 7}
	at := time.Now().UTC().Add(-time.Second)
	valid := InputObservation{Incarnation: hello.Incarnation, ChildGeneration: 7, ObservedAt: at, InputState: "unknown", DraftSince: &at, LastControllerInput: &at, UnconfirmedInputBytes: 4}
	for _, change := range []func(*InputObservation){
		func(*InputObservation) {},
		func(o *InputObservation) { o.Incarnation = strings.Repeat("b", 32) },
		func(o *InputObservation) { o.ChildGeneration++ },
		func(o *InputObservation) { o.ObservedAt = time.Time{} },
		func(o *InputObservation) { o.ObservedAt = time.Now().Add(time.Hour) },
		func(o *InputObservation) { o.ObservedAt = time.Now().Add(-time.Hour) },
		func(o *InputObservation) { o.InputState = "human_idle" },
		func(o *InputObservation) { o.InputState = "empty" },
		func(o *InputObservation) { o.DraftSince = nil },
		func(o *InputObservation) { o.LastControllerInput = nil },
	} {
		observation := valid
		change(&observation)
		response := frame("input_status")
		response.InputObservation = &observation
		client, conn := inputStatusClientFixture(t, response, hello)
		got, err := client.InputStatus(context.Background())
		if (observation == valid) != (err == nil && got.UnconfirmedInputBytes == 4) {
			t.Fatal("client accepted stale/misbound/inconsistent optional metadata")
		}
		request, readErr := (&framedConn{conn: &memoryConnection{input: bytes.NewReader(conn.output.Bytes())}}).read(context.Background(), operationWait)
		if readErr != nil || request.Op != "input_status" || request.Incarnation != hello.Incarnation || !validClientFrame(request, false) {
			t.Fatal("client changed the isolated optional request contract")
		}
	}
	response := frame("status")
	response.State = &State{Name: "fixture", Incarnation: hello.Incarnation}
	hello.Name = "fixture"
	client, conn := inputStatusClientFixture(t, response, hello)
	if _, err := client.Status(context.Background()); err != nil {
		t.Fatal("legacy status no longer works without input metadata")
	}
	if bytes.Contains(conn.output.Bytes(), []byte("input_")) {
		t.Fatal("legacy client status began sending optional input fields")
	}
}

func TestInputStatusClientRejectsSpuriousReplyFields(t *testing.T) {
	hello := Hello{Incarnation: strings.Repeat("a", 32), ChildGeneration: 7}
	observation := InputObservation{Incarnation: hello.Incarnation, ChildGeneration: 7, ObservedAt: time.Now().Add(-time.Second), InputState: "unknown"}
	for _, change := range []func(*wireFrame){
		func(f *wireFrame) { f.InputObservation = nil },
		func(f *wireFrame) { f.Op = "status" },
		func(f *wireFrame) { f.State = &State{} },
		func(f *wireFrame) { f.Hello = &Hello{} },
		func(f *wireFrame) { f.Data = []byte("private-screen-fixture") },
		func(f *wireFrame) { f.Sequence = 1 },
		func(f *wireFrame) { f.Reason = "free-form error" },
		func(f *wireFrame) { f.Incarnation = hello.Incarnation },
		func(f *wireFrame) { f.ReadOnly = true },
		func(f *wireFrame) { f.TakeControl = true },
		func(f *wireFrame) { f.Cols, f.Rows = 80, 24 },
	} {
		response := frame("input_status")
		response.InputObservation = &observation
		change(&response)
		client, _ := inputStatusClientFixture(t, response, hello)
		if _, err := client.InputStatus(context.Background()); !errors.Is(err, ErrProtocol) {
			t.Fatal("input status accepted mixed metadata or raw screen fields")
		}
	}
}

type inputStatusTestPeer struct {
	managerPeer
	observation InputObservation
	err         error
	calls       int
}

func (p *inputStatusTestPeer) InputStatus(ctx context.Context) (InputObservation, error) {
	p.calls++
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > time.Second {
		return InputObservation{}, errors.New("unbounded fixture probe")
	}
	return p.observation, p.err
}

func TestInputStatusOptionalFailureDegradesOnlyTheMetadata(t *testing.T) {
	at := time.Now().UTC().Add(-time.Second)
	state := State{Incarnation: strings.Repeat("a", 32), ChildGeneration: 7}
	valid := InputObservation{Incarnation: state.Incarnation, ChildGeneration: 7, ObservedAt: at, InputState: "draft", DraftSince: &at, LastControllerInput: &at, UnconfirmedInputBytes: 4}
	for _, mode := range []string{"valid", "old holder", "malformed", "stale generation", "policy deny", "unknown policy", "not running"} {
		t.Run(mode, func(t *testing.T) {
			declaration := defaultDeclaration()
			result := ManagedStatus{State: state, Classification: "running"}
			peer := &inputStatusTestPeer{observation: valid}
			switch mode {
			case "old holder":
				peer.err = ErrProtocol
			case "malformed":
				peer.observation.InputState = "free-form evidence"
			case "stale generation":
				peer.observation.ChildGeneration++
			case "policy deny":
				declaration.Attach.Local = "deny"
			case "unknown policy":
				declaration.Attach.Local = ""
			case "not running":
				result.Classification = "holder_outdated"
			}
			classification := result.Classification
			projectInputStatus(context.Background(), &result, declaration, peer)
			if result.Classification != classification || result.State != state {
				t.Fatal("optional observation changed holder liveness or persisted state")
			}
			if mode == "valid" {
				if result.InputState != "draft" || result.DraftSince == nil || result.InputObservedAt == nil || result.UnconfirmedInputBytes != 4 || peer.calls != 1 {
					t.Fatal("valid live metadata missing from status projection")
				}
			} else if result.InputState != "unknown" || result.DraftSince != nil || result.InputObservedAt != nil || result.UnconfirmedInputBytes != 0 {
				t.Fatal("invalid/unsupported metadata retained a current input claim")
			}
			if oneOf(mode, "policy deny", "unknown policy", "not running") && peer.calls != 0 {
				t.Fatal("ineligible status path probed live input metadata")
			}
		})
	}
}
