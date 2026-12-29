package declaredsession

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func webAttachFrame(h *holder, readonly, takeControl bool) wireFrame {
	f := frame("attach")
	f.Incarnation, f.Cols, f.Rows = h.state.Incarnation, 80, 24
	f.ReadOnly, f.TakeControl, f.Web = readonly, takeControl, true
	return f
}

func activeWebTerminal(h *holder) {
	h.terminal = &terminalIO{queue: make(chan inputOperation, viewerQueueSize), done: make(chan struct{}), generation: h.state.ChildGeneration}
}

func TestWebAttachDefaultsToReadonlyEvenWhenLocalIsInteractive(t *testing.T) {
	h, _ := holderFixture()
	if h.declaration.Attach.Web != "readonly" || h.declaration.Attach.Local != "interactive" {
		t.Fatalf("fixture defaults changed: %+v", h.declaration.Attach)
	}
	activeWebTerminal(h)
	viewer := testViewer("web", false)
	reply := h.attach(holderRequest{viewer: viewer, frame: webAttachFrame(h, false, true)})
	if reply.err != nil || !reply.frame.ReadOnly || !viewer.ceiling || !viewer.web {
		t.Fatalf("omitted web policy did not attach readonly: %+v", reply)
	}
	if h.controlPending || h.controller != "" {
		t.Fatal("a readonly web viewer started a control transfer")
	}
	// A proxy regression that forwards input or resize is still refused here.
	for _, op := range []string{"input", "resize", "take_control"} {
		f := frame(op)
		f.Data, f.Cols, f.Rows = []byte("typed"), 90, 30
		if got := h.viewerOperation(holderRequest{viewer: viewer, frame: f}); !errors.Is(got.err, ErrRole) {
			t.Fatalf("readonly web %s granted", op)
		}
	}
	h.controller = viewer.id // corrupted bookkeeping is not authority
	f := frame("input")
	f.Data = []byte("typed")
	if got := h.viewerOperation(holderRequest{viewer: viewer, frame: f}); !errors.Is(got.err, ErrRole) || len(h.terminal.queue) != 0 {
		t.Fatal("readonly web input reached the terminal")
	}
}

func TestHeadlessWebAttachRemainsReadonlyWhenWebPolicyIsInteractive(t *testing.T) {
	h, _ := headlessFixture()
	h.declaration.Attach.Web = "interactive"
	viewer := testViewer("web", false)
	reply := h.attach(holderRequest{viewer: viewer, frame: webAttachFrame(h, false, true)})
	if reply.err != nil || !reply.frame.ReadOnly || !viewer.ceiling || h.controlPending {
		t.Fatalf("headless web viewer granted control: %+v", reply)
	}
	if got := h.viewerOperation(holderRequest{viewer: viewer, frame: frame("take_control")}); !errors.Is(got.err, ErrRole) {
		t.Fatalf("headless web viewer took control: %v", got.err)
	}
}

func TestWebAttachDenyRefusesWithStableReason(t *testing.T) {
	h, _ := holderFixture()
	h.declaration.Attach.Web = "deny"
	viewer := testViewer("web", false)
	reply := h.attach(holderRequest{viewer: viewer, frame: webAttachFrame(h, true, false)})
	if !errors.Is(reply.err, ErrAttachDenied) || len(h.viewers) != 0 {
		t.Fatal("web deny attached a viewer")
	}
	if got := viewerOperationReason(reply.err); got != "attach_denied" {
		t.Fatalf("reason %q", got)
	}
	if attachmentDisconnectReason("attach_denied") != "attach_denied" {
		t.Fatal("attach_denied is not a reviewed disconnect reason")
	}
	// Local deny is independent of web, and web deny leaves local alone.
	local := testViewer("local", false)
	request := webAttachFrame(h, false, false)
	request.Web = false
	if reply := h.attach(holderRequest{viewer: local, frame: request}); reply.err != nil {
		t.Fatal("web deny refused a local viewer")
	}
	h.declaration.Attach.Local = "deny"
	if reply := h.attach(holderRequest{viewer: testViewer("local2", false), frame: request}); !errors.Is(reply.err, ErrAttachDenied) {
		t.Fatal("local deny not refused")
	}
}

func TestWebInteractiveOnlyWhenDeclaredAndClientMayOnlyNarrow(t *testing.T) {
	h, _ := holderFixture()
	h.declaration.Attach.Web = "interactive"
	activeWebTerminal(h)
	viewer := testViewer("web", false)
	reply := h.attach(holderRequest{viewer: viewer, frame: webAttachFrame(h, false, false)})
	if reply.err != nil || viewer.ceiling || !h.controlPending {
		t.Fatalf("declared interactive web did not request control: %+v", reply)
	}
	h.acceptControl(controlReady{viewer: viewer.id, epoch: h.epoch, generation: h.state.ChildGeneration, ok: true})
	if h.controller != viewer.id {
		t.Fatal("declared interactive web viewer did not become controller")
	}
	f := frame("input")
	f.Data = []byte("ls\n")
	if got := h.viewerOperation(holderRequest{viewer: viewer, frame: f}); got.err != nil {
		t.Fatalf("controller input refused: %v", got.err)
	}

	// A readonly request is a ceiling the client keeps.
	reader := testViewer("web-reader", false)
	if reply := h.attach(holderRequest{viewer: reader, frame: webAttachFrame(h, true, false)}); reply.err != nil || !reader.ceiling {
		t.Fatal("requested readonly web viewer was not capped")
	}

	// Narrowing the declaration on reload narrows a later transfer too.
	h.declaration.Attach.Web = "readonly"
	h.controlPending = true
	h.acceptControl(controlReady{viewer: viewer.id, epoch: h.epoch, generation: h.state.ChildGeneration, ok: true})
	if got := h.viewerOperation(holderRequest{viewer: viewer, frame: frame("take_control")}); !errors.Is(got.err, ErrRole) {
		t.Fatal("take_control granted after web policy narrowed")
	}
}

func TestWebAttachCountsTowardMaxViewers(t *testing.T) {
	h, _ := holderFixture()
	h.declaration.Attach.MaxViewers = 2
	for i, id := range []string{"a", "b", "c"} {
		reply := h.attach(holderRequest{viewer: testViewer(id, false), frame: webAttachFrame(h, true, false)})
		if (i < 2) != (reply.err == nil) {
			t.Fatalf("viewer %s: %v", id, reply.err)
		}
	}
}

func TestWebFieldOnlyOnAttachFrame(t *testing.T) {
	h, _ := holderFixture()
	attach := webAttachFrame(h, true, false)
	if !validClientFrame(attach, false) {
		t.Fatal("web attach refused")
	}
	for _, op := range []string{"input", "resize", "take_control", "detach", "ping"} {
		f := frame(op)
		f.Web = true
		if op == "input" {
			f.Data = []byte("x")
		}
		if op == "resize" {
			f.Cols, f.Rows = 80, 24
		}
		if validClientFrame(f, true) {
			t.Fatalf("web flag accepted on %s", op)
		}
	}
	for _, op := range []string{"status", "viewers"} {
		f := frame(op)
		f.Web = true
		if validClientFrame(f, false) {
			t.Fatalf("web flag accepted on %s", op)
		}
	}
	raw := []byte(`{"version":2,"op":"attach","incarnation":"0123456789abcdef0123456789abcdef","web":true,"cols":80,"rows":24}`)
	decoded, err := decodeFrame(raw)
	if err != nil || !decoded.Web {
		t.Fatal("canonical web attach frame not decoded")
	}
}

func TestClientAttachSendsWebIntentAndHolderReasonSurvives(t *testing.T) {
	incarnation := "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		web       bool
		clientWeb bool
		reason    string
	}{{true, false, "attach_denied"}, {false, false, "attach_denied"}, {false, true, "attach_denied"}} {
		refusal := &memoryConnection{input: bytes.NewReader(nil)}
		if err := (&framedConn{conn: refusal}).write(context.Background(), disconnectFrame(tc.reason)); err != nil {
			t.Fatal(err)
		}
		connection := &memoryConnection{input: bytes.NewReader(append([]byte(nil), refusal.output.Bytes()...))}
		client := &Client{framed: &framedConn{conn: connection}, hello: Hello{Incarnation: incarnation}, web: tc.clientWeb}
		_, err := client.Attach(context.Background(), AttachOptions{ReadOnly: true, Web: tc.web, Cols: 80, Rows: 24})
		if AttachmentDisconnectReason(err) != tc.reason {
			t.Fatalf("reason not surfaced: %v", err)
		}
		sent, err := (&framedConn{conn: &memoryConnection{input: bytes.NewReader(connection.output.Bytes())}}).read(context.Background(), operationWait)
		if err != nil || sent.Op != "attach" || sent.Web != (tc.web || tc.clientWeb) || !sent.ReadOnly || !validClientFrame(sent, false) {
			t.Fatalf("attach frame: %+v %v", sent, err)
		}
	}
}
