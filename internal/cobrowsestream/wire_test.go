package cobrowsestream

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInitMessageMarshal(t *testing.T) {
	b, err := NewInitMessage("cb-abc").Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if m["type"] != "init" {
		t.Errorf("type = %v, want init", m["type"])
	}
	if m["codec"] != "mjpeg" {
		t.Errorf("codec = %v, want mjpeg", m["codec"])
	}
	if m["sessionId"] != "cb-abc" {
		t.Errorf("sessionId = %v, want cb-abc", m["sessionId"])
	}
}

func TestParseInputMessage(t *testing.T) {
	cases := []struct {
		name string
		in   string
		ok   bool
		typ  string
	}{
		{"mouse", `{"type":"mouse","event":"mousePressed","x":0.5,"y":0.25,"button":"left"}`, true, InputTypeMouse},
		{"key", `{"type":"key","keyEvent":"keyDown","key":"a","text":"a"}`, true, InputTypeKey},
		{"paste", `{"type":"paste","text":"synthetic\ntext 🌏"}`, true, "paste"},
		{"empty paste", `{"type":"paste","text":""}`, false, ""},
		{"max-size paste", `{"type":"paste","text":"` + strings.Repeat("x", 4096) + `"}`, true, "paste"},
		{"multibyte max-size paste", `{"type":"paste","text":"` + strings.Repeat("🌏", 1024) + `"}`, true, "paste"},
		{"oversized paste", `{"type":"paste","text":"` + strings.Repeat("x", 4097) + `"}`, false, ""},
		{"multibyte oversized paste", `{"type":"paste","text":"` + strings.Repeat("🌏", 1025) + `"}`, false, ""},

		{"select probe", `{"type":"select_probe","x":0.5,"y":0.25,"probe_id":"probe-one"}`, true, InputTypeSelectProbe},
		{"select", `{"type":"select","x":0.5,"y":0.25,"value":"VT"}`, true, InputTypeSelect},
		{"selection read", `{"type":"selection_read","request_id":"copy_1"}`, true, InputTypeSelectionRead},
		{"selection read without id", `{"type":"selection_read"}`, false, ""},
		{"selection read bad id", `{"type":"selection_read","request_id":"bad text"}`, false, ""},
		{"selection read long id", `{"type":"selection_read","request_id":"` + strings.Repeat("x", 65) + `"}`, false, ""},
		{"unknown type", `{"type":"scroll"}`, false, ""},
		{"no type", `{"x":0.5}`, false, ""},
		{"garbage", `not json`, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, ok := parseInputMessage([]byte(tc.in))
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && m.Type != tc.typ {
				t.Errorf("type = %q, want %q", m.Type, tc.typ)
			}
		})
	}
	probe, ok := parseInputMessage([]byte(`{"type":"select_probe","probe_id":"probe-one"}`))
	if !ok || probe.ProbeID != "probe-one" {
		t.Fatalf("probe id was not parsed: %#v, ok=%v", probe, ok)
	}
	selection, ok := parseInputMessage([]byte(`{"type":"selection_read","request_id":"copy_1"}`))
	if !ok || selection.RequestID != "copy_1" {
		t.Fatalf("selection request id was not parsed: %#v, ok=%v", selection, ok)
	}
}

func TestClamp01(t *testing.T) {
	cases := []struct{ in, want float64 }{
		{-0.5, 0}, {0, 0}, {0.5, 0.5}, {1, 1}, {1.5, 1},
	}
	for _, tc := range cases {
		if got := clamp01(tc.in); got != tc.want {
			t.Errorf("clamp01(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestMouseButtonDefaultsToNone(t *testing.T) {
	if got := mouseButton(""); got != "none" {
		t.Errorf("empty button = %q, want none", got)
	}
	if got := mouseButton("bogus"); got != "none" {
		t.Errorf("unknown button = %q, want none", got)
	}
	if got := mouseButton("left"); got != "left" {
		t.Errorf("left button = %q, want left", got)
	}
}

func TestFrameHolderCoalesces(t *testing.T) {
	h := newFrameHolder()
	// Many sets while nobody is taking: only the latest survives, signal is
	// one-deep -> memory bounded to one frame no matter how far behind a viewer is.
	for i := 0; i < 100; i++ {
		h.set(1, []byte{byte(i)})
	}
	// Exactly one signal is pending (buffered channel of size 1).
	select {
	case <-h.signal:
	default:
		t.Fatal("expected a pending signal after sets")
	}
	got := h.take()
	if len(got) != 1 || got[0] != 99 {
		t.Fatalf("take = %v, want latest [99]", got)
	}
	// After take, the slot is empty.
	if got := h.take(); got != nil {
		t.Errorf("second take = %v, want nil", got)
	}
	// No extra signals buffered.
	select {
	case <-h.signal:
		t.Fatal("unexpected extra signal")
	default:
	}
}

func TestFrameHolderRejectsOldCallbackAfterTargetSwitch(t *testing.T) {
	h := newFrameHolder()
	oldEpoch, _ := h.current()
	callbackReady := make(chan struct{})
	resumeCallback := make(chan struct{})
	callbackDone := make(chan struct{})
	go func() {
		// The old CDP callback has its page epoch but has not published yet.
		close(callbackReady)
		<-resumeCallback
		h.set(oldEpoch, []byte("old page"))
		close(callbackDone)
	}()
	<-callbackReady
	newEpoch := h.advance()
	close(resumeCallback)
	<-callbackDone
	// The stream writer takes only from this holder. No old page bytes can
	// become a binary viewer frame after the target was invalidated.
	if frame := h.take(); frame != nil {
		t.Fatalf("old target frame survived switch: %q", frame)
	}
	h.setFallback(oldEpoch, []byte("old fallback"))
	if frame := h.take(); frame != nil {
		t.Fatalf("old fallback survived switch: %q", frame)
	}
	h.set(newEpoch, []byte("new page"))
	if frame := h.take(); string(frame) != "new page" {
		t.Fatalf("new target frame = %q", frame)
	}
}
