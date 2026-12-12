package declaredsession

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestScreenSnapshotExplicitReadReturnsOnlyCurrentLocalScreen(t *testing.T) {
	h := holderScreenFixture(t)
	h.declaration.Attach.Local = "interactive"
	holderFrame(t, h, "synthetic-local-screen")
	observation := h.observeScreen()
	if !observation.ScreenAvailable {
		t.Fatal("synthetic renderer not available")
	}
	request := frame("screen")
	request.Incarnation = h.state.Incarnation
	if !validClientFrame(request, false) || validClientFrame(request, true) {
		t.Fatal("explicit screen read not isolated from attached input operations")
	}
	replies := make(chan holderReply, 1)
	h.request(holderRequest{frame: request, reply: replies})
	reply := <-replies
	raw, err := json.Marshal(reply.frame)
	if reply.err != nil || reply.frame.Op != "screen" || err != nil || !bytes.Contains(raw, []byte("synthetic-local-screen")) {
		t.Fatal("explicit local read did not return the current synthetic screen")
	}
	metadata, err := json.Marshal(h.inputStatus())
	if err != nil || bytes.Contains(metadata, []byte("synthetic-local-screen")) {
		t.Fatal("screen text entered ordinary metadata status")
	}
}

func TestScreenSnapshotPolicyIncarnationAndCurrentEvidence(t *testing.T) {
	for _, mode := range []string{"readonly", "deny", "unknown policy", "old incarnation", "partial output", "resize", "pending output", "quarantine", "retired"} {
		t.Run(mode, func(t *testing.T) {
			h := holderScreenFixture(t)
			h.declaration.Attach.Local = "interactive"
			holderFrame(t, h, "synthetic-local-screen")
			request := frame("screen")
			request.Incarnation = h.state.Incarnation
			switch mode {
			case "readonly":
				h.declaration.Attach.Local = "readonly"
			case "deny":
				h.declaration.Attach.Local = "deny"
			case "unknown policy":
				h.declaration.Attach.Local = ""
			case "old incarnation":
				request.Incarnation = strings.Repeat("c", 32)
			case "partial output":
				h.screenOutput(outputPart{generation: h.state.ChildGeneration, data: []byte("\x1b[")})
			case "resize":
				h.screenResize(90, 30)
			case "pending output":
				h.outputPending = &outputPart{generation: h.state.ChildGeneration, data: []byte("pending")}
			case "quarantine":
				h.quarantined = true
			case "retired":
				h.retireObservation("fixture_retired")
			}
			replies := make(chan holderReply, 1)
			h.request(holderRequest{frame: request, reply: replies})
			reply := <-replies
			if mode == "readonly" {
				if reply.err != nil || reply.frame.ScreenSnapshot == nil {
					t.Fatal("local readonly policy lost its read access")
				}
			} else if reply.err == nil || reply.frame.ScreenSnapshot != nil {
				t.Fatal("unavailable or refused screen retained sensitive text")
			}
		})
	}
}

func TestScreenSnapshotClientBindingBoundsAndDiagnosticPrivacy(t *testing.T) {
	hello := Hello{Incarnation: strings.Repeat("a", 32), ChildGeneration: 7}
	valid := ScreenSnapshot{Input: InputObservation{Incarnation: hello.Incarnation, ChildGeneration: 7, ObservedAt: time.Now().Add(-time.Second), InputState: "unknown"}, Text: "synthetic-local-screen\nplain"}
	for _, format := range []string{"%s", "%v", "%+v", "%#v"} {
		if strings.Contains(fmt.Sprintf(format, valid), "synthetic-local-screen") {
			t.Fatal("diagnostic formatting exposed screen text")
		}
	}
	for _, mode := range []string{"valid", "generation", "incarnation", "stale", "control", "utf8", "oversized", "mixed fields", "wrong op", "missing snapshot"} {
		t.Run(mode, func(t *testing.T) {
			value := valid
			response := frame("screen")
			switch mode {
			case "generation":
				value.Input.ChildGeneration++
			case "incarnation":
				value.Input.Incarnation = strings.Repeat("b", 32)
			case "stale":
				value.Input.ObservedAt = time.Now().Add(-time.Hour)
			case "control":
				value.Text = "\x1b[2J"
			case "utf8":
				value.Text = string([]byte{0xff})
			case "oversized":
				value.Text = strings.Repeat("x", maxScreenText+1)
			case "mixed fields":
				response.InputObservation = &value.Input
			case "wrong op":
				response.Op = "status"
			}
			// JSON encoding replaces invalid UTF-8, so validate that boundary
			// directly rather than claiming the replacement proves wire rejection.
			if mode == "utf8" {
				if value.valid(hello.Incarnation, hello.ChildGeneration, time.Now()) {
					t.Fatal("invalid local UTF-8 accepted")
				}
				return
			}
			response.ScreenSnapshot = &value
			if mode == "missing snapshot" {
				response.ScreenSnapshot = nil
			}
			client, conn := inputStatusClientFixture(t, response, hello)
			got, err := client.Screen(context.Background())
			if mode == "valid" {
				if err != nil || got.Text != valid.Text {
					t.Fatal("bounded explicit screen read failed")
				}
			} else if err == nil || got.Text != "" {
				t.Fatal("invalid reply exposed text")
			}
			request, err := (&framedConn{conn: &memoryConnection{input: bytes.NewReader(conn.output.Bytes())}}).read(context.Background(), operationWait)
			if err != nil || request.Op != "screen" || request.Incarnation != hello.Incarnation || !validClientFrame(request, false) {
				t.Fatal("screen read became a terminal operation")
			}
		})
	}
}

func TestScreenSnapshotCannotBeSuppliedByClientOrMixedIntoMetadata(t *testing.T) {
	for _, op := range []string{"screen", "input_status", "status", "input", "attach"} {
		request := frame(op)
		request.Incarnation = strings.Repeat("a", 32)
		request.ScreenSnapshot = &ScreenSnapshot{Text: "synthetic"}
		if validClientFrame(request, false) || validClientFrame(request, true) {
			t.Fatal("caller-supplied screen evidence accepted")
		}
	}
	hello := Hello{Incarnation: strings.Repeat("a", 32), ChildGeneration: 7}
	response := frame("input_status")
	response.InputObservation = &InputObservation{Incarnation: hello.Incarnation, ChildGeneration: 7, ObservedAt: time.Now().Add(-time.Second), InputState: "unknown"}
	response.ScreenSnapshot = &ScreenSnapshot{Input: *response.InputObservation, Text: "synthetic"}
	client, _ := inputStatusClientFixture(t, response, hello)
	if _, err := client.InputStatus(context.Background()); err == nil {
		t.Fatal("metadata operation accepted sensitive screen field")
	}
}

func TestScreenSnapshotReplyFieldsAreClosedAndPlainLayoutIsNotIdleProof(t *testing.T) {
	hello := Hello{Incarnation: strings.Repeat("a", 32), ChildGeneration: 7}
	value := ScreenSnapshot{Input: InputObservation{Incarnation: hello.Incarnation, ChildGeneration: 7, ObservedAt: time.Now().Add(-time.Second), InputState: "unknown"}, Text: "synthetic"}
	for _, change := range []func(*wireFrame){
		func(f *wireFrame) { f.State = &State{} },
		func(f *wireFrame) { f.Hello = &Hello{} },
		func(f *wireFrame) { f.Data = []byte("synthetic") },
		func(f *wireFrame) { f.Incarnation = hello.Incarnation },
		func(f *wireFrame) { f.Sequence = 1 },
		func(f *wireFrame) { f.Reason = "arbitrary" },
		func(f *wireFrame) { f.ReadOnly = true },
		func(f *wireFrame) { f.TakeControl = true },
		func(f *wireFrame) { f.Cols, f.Rows = 80, 24 },
	} {
		response := frame("screen")
		response.ScreenSnapshot = &value
		change(&response)
		client, _ := inputStatusClientFixture(t, response, hello)
		if got, err := client.Screen(context.Background()); err == nil || got.Text != "" {
			t.Fatal("screen accepted mixed reply fields")
		}
	}
	for _, raw := range []string{
		`{"version":2,"op":"status","screen_snapshot":{"text":"synthetic"}}`,
		`{"version":2,"op":"screen","screen_snapshot":{"Text":"synthetic"}}`,
		`{"version":2,"op":"screen","screen_snapshot":{"text":"first","text":"second"}}`,
		`{"version":2,"op":"screen","screen_snapshot":{"text":"synthetic","extra":true}}`,
	} {
		if _, err := decodeFrame([]byte(raw)); err == nil {
			t.Fatal("ambiguous or misplaced screen field accepted")
		}
	}
	for _, text := range []string{modelFrame(""), "ordinary output\r\n$ "} {
		h := holderScreenFixture(t)
		if !h.output(outputPart{generation: h.state.ChildGeneration, data: []byte(text)}) {
			t.Fatal("fixture output refused")
		}
		state, controller := h.state, h.controller
		snapshot, err := h.screenSnapshot()
		if err != nil || strings.ContainsAny(snapshot.Text, "\r\x1b") || (strings.Contains(text, "ordinary") && snapshot.Input.InputState != "unknown") {
			t.Fatal("plain local screen was unavailable or became guessed idle")
		}
		if h.state != state || h.controller != controller || len(h.terminal.queue) != 0 {
			t.Fatal("snapshot read changed lifecycle, controller or queued input")
		}
	}
}

func TestScreenSnapshotTextCeilingFitsTheFramedJSONCeiling(t *testing.T) {
	hello := Hello{Incarnation: strings.Repeat("a", 32), ChildGeneration: 7}
	value := ScreenSnapshot{Input: InputObservation{Incarnation: hello.Incarnation, ChildGeneration: 7, ObservedAt: time.Now().Add(-time.Second), InputState: "unknown"}, Text: strings.Repeat("<", maxScreenText)}
	response := frame("screen")
	response.ScreenSnapshot = &value
	client, _ := inputStatusClientFixture(t, response, hello)
	got, err := client.Screen(context.Background())
	if err != nil || len(got.Text) != maxScreenText {
		t.Fatal("HTML-escaped bounded snapshot exceeded framing or was truncated")
	}
	for _, control := range []string{"\x00", "\r", "\x1b", "\x7f", "\u009b"} {
		value.Text = control
		if value.valid(hello.Incarnation, hello.ChildGeneration, time.Now()) {
			t.Fatal("terminal control accepted in plain snapshot")
		}
	}
}
