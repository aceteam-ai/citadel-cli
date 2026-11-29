package declaredsession

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

// This exercises Client -> framing -> the actual holder server -> request
// dispatch -> renderer/ledger. net.Pipe is in-memory only. Peer admission and
// host/container custody are deliberately not claimed by this fixture.
type screenTransportFixture struct {
	holder  *holder
	ctx     context.Context
	actions chan func(*holder)
}

func newScreenTransportFixture(t *testing.T, guarantee string) *screenTransportFixture {
	t.Helper()
	h := holderScreenFixture(t)
	h.declaration.Attach.Local = "interactive"
	h.state.ProtocolVersion, h.state.BinaryVersion = ProtocolVersion, "synthetic"
	h.state.Guarantee = guarantee
	if guarantee == ContainerGuarantee {
		h.state.Holder.PID = 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	h.ctx = ctx
	fixture := &screenTransportFixture{holder: h, ctx: ctx, actions: make(chan func(*holder))}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case request := <-h.requests:
				h.request(request)
			case action := <-fixture.actions:
				action(h)
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("synthetic holder actor did not stop")
		}
	})
	return fixture
}

func (f *screenTransportFixture) act(t *testing.T, action func(*holder)) {
	t.Helper()
	done := make(chan struct{})
	select {
	case f.actions <- func(h *holder) { action(h); close(done) }:
	case <-f.ctx.Done():
		t.Fatal("synthetic actor unavailable")
	}
	select {
	case <-done:
	case <-f.ctx.Done():
		t.Fatal("synthetic actor action timed out")
	}
}

func (f *screenTransportFixture) client(t *testing.T) *Client {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	server := &holderServers{holder: f.holder, ctx: f.ctx}
	go func() {
		defer close(done)
		defer serverConn.Close()
		server.serve(serverConn, 0)
	}()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("synthetic server connection did not stop")
		}
	})
	framed := &framedConn{conn: clientConn}
	hello, err := framed.read(f.ctx, time.Second)
	if err != nil || hello.Op != "hello" || hello.Hello == nil {
		t.Fatal("real server handshake unavailable on in-memory connection")
	}
	return &Client{framed: framed, hello: *hello.Hello}
}

func (f *screenTransportFixture) output(t *testing.T, text string) {
	t.Helper()
	applied := false
	f.act(t, func(h *holder) {
		applied = h.output(outputPart{generation: h.state.ChildGeneration, data: []byte(modelFrame(text))})
	})
	if !applied {
		t.Fatal("synthetic terminal output refused")
	}
}

func TestScreenTransportRoundTripPreservesInputDebtAndMetadataPrivacy(t *testing.T) {
	for _, guarantee := range []string{"verified_user_scope", ContainerGuarantee} {
		t.Run(guarantee, func(t *testing.T) {
			fixture := newScreenTransportFixture(t, guarantee)
			fixture.output(t, "")
			client := fixture.client(t)
			input, err := client.InputStatus(fixture.ctx)
			if err != nil || input.InputState != "empty" || input.UnconfirmedInputBytes != 0 {
				t.Fatal("optional metadata operation failed through real server dispatch")
			}
			const pasted = "synthetic-unsubmitted-paste\r"
			const visible = "synthetic-visible-draft"
			fixture.act(t, func(h *holder) {
				viewer := testViewer(strings.Repeat("a", 32), false)
				h.viewers[viewer.id], h.controller = viewer, viewer.id
				request := frame("input")
				request.Data = []byte(pasted)
				if h.viewerOperation(holderRequest{viewer: viewer, frame: request}).err != nil {
					t.Error("synthetic controller input refused")
				}
			})
			fixture.output(t, visible)
			input, err = client.InputStatus(fixture.ctx)
			if err != nil || input.InputState != "draft" || input.UnconfirmedInputBytes != uint64(len(pasted)) || input.DraftSince == nil || input.LastControllerInput == nil {
				t.Fatal("live metadata lost queued input debt")
			}
			snapshot, err := client.Screen(fixture.ctx)
			if err != nil || !strings.Contains(snapshot.Text, visible) || strings.Contains(snapshot.Text, pasted) || snapshot.Input.UnconfirmedInputBytes != input.UnconfirmedInputBytes {
				t.Fatal("explicit screen read lost current text or independent input debt")
			}
			fixture.output(t, "")
			after, err := client.InputStatus(fixture.ctx)
			if err != nil || after.InputState != "unknown" || after.UnconfirmedInputBytes != input.UnconfirmedInputBytes || after.DraftSince == nil || !after.DraftSince.Equal(*input.DraftSince) {
				t.Fatal("Enter and an empty redraw became verified submission through transport")
			}
			state, err := client.Status(fixture.ctx)
			if err != nil || state.Guarantee != guarantee || state.ChildGeneration != client.Hello().ChildGeneration {
				t.Fatal("optional reads changed legacy status/custody")
			}
			fixture.act(t, func(h *holder) {
				raw, marshalErr := json.Marshal([]any{h.state, h.hello(), h.logs.(*fakeHolderLogs).events, after})
				if marshalErr != nil || bytes.Contains(raw, []byte(visible)) || bytes.Contains(raw, []byte(pasted)) {
					t.Error("sensitive terminal text entered ordinary metadata")
				}
				if len(h.terminal.queue) != 1 || len(h.inputLedger.history) != 1 || h.controller != strings.Repeat("a", 32) {
					t.Error("read-only transport changed input admission or ownership")
				}
			})
		})
	}
}

func TestScreenTransportRechecksPolicyAndCurrentGenerationOnEveryRead(t *testing.T) {
	for _, guarantee := range []string{"verified_user_scope", ContainerGuarantee} {
		for _, boundary := range []string{"deny", "readonly", "incarnation", "generation", "partial output", "pending output", "queued output", "control handoff", "stop", "quarantine", "storage", "retired"} {
			t.Run(guarantee+"/"+boundary, func(t *testing.T) {
				fixture := newScreenTransportFixture(t, guarantee)
				fixture.output(t, "synthetic-current-screen")
				client := fixture.client(t)
				if _, err := client.Screen(fixture.ctx); err != nil {
					t.Fatal("positive screen round trip missing")
				}
				fixture.act(t, func(h *holder) {
					switch boundary {
					case "deny":
						h.declaration.Attach.Local = "deny"
					case "readonly":
						h.declaration.Attach.Local = "readonly"
					case "incarnation":
						h.state.Incarnation = strings.Repeat("c", 32)
					case "generation":
						h.state.ChildGeneration++
						h.startScreen()
						if !h.output(outputPart{generation: h.state.ChildGeneration, data: []byte(modelFrame("synthetic-next-generation"))}) {
							t.Error("synthetic next-generation output refused")
						}
					case "partial output":
						h.output(outputPart{generation: h.state.ChildGeneration, data: []byte("\x1b[")})
					case "pending output":
						h.outputPending = &outputPart{generation: h.state.ChildGeneration, data: []byte("synthetic-pending")}
					case "queued output":
						h.parts <- outputPart{generation: h.state.ChildGeneration, data: []byte("synthetic-queued")}
					case "control handoff":
						h.controlPending = true
					case "stop":
						h.stopRequested = true
					case "quarantine":
						h.quarantined = true
					case "storage":
						h.storageFailed = true
					case "retired":
						h.retireObservation("fixture_retired")
					}
				})
				snapshot, err := client.Screen(fixture.ctx)
				if boundary == "readonly" {
					if err != nil || !strings.Contains(snapshot.Text, "synthetic-current-screen") {
						t.Fatal("readonly policy refused its explicit local read")
					}
				} else if err == nil || snapshot.Text != "" {
					t.Fatal("old connection returned unavailable or differently bound text")
				}
				if boundary == "generation" {
					if old, oldErr := client.InputStatus(fixture.ctx); oldErr == nil || old != (InputObservation{}) {
						t.Fatal("old hello accepted new-generation input metadata")
					}
				}
				// Reconnect after a synthetic child change. The old hello must
				// not bind the new child, while a fresh hello can read it.
				fresh := fixture.client(t)
				input, inputErr := fresh.InputStatus(fixture.ctx)
				if boundary == "deny" {
					if inputErr == nil {
						t.Fatal("denied metadata read accepted after reconnect")
					}
				} else if inputErr != nil {
					t.Fatal("optional metadata lost its conservative unknown response")
				} else if boundary != "readonly" && boundary != "incarnation" && boundary != "generation" {
					if input.InputState != "unknown" {
						t.Fatal("unavailable screen left usable input state")
					}
				}
				if boundary == "generation" {
					next, readErr := fresh.Screen(fixture.ctx)
					if readErr != nil || !strings.Contains(next.Text, "synthetic-next-generation") || next.Input.ChildGeneration != fresh.Hello().ChildGeneration {
						t.Fatal("fresh connection could not read the new generation")
					}
				}
			})
		}
	}
}
