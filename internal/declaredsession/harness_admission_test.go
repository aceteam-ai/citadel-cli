package declaredsession

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Declaration and actor fixtures only; no vendor process or credential read.
func qwenHostDeclaration(t *testing.T) Declaration {
	t.Helper()
	raw := fmt.Sprintf("sessions:\n  - name: sample-session\n    harness: qwen\n    command: [example-harness, literal-argument]\n    command_restart: [example-harness, restart-argument]\n    cwd: %q\n", t.TempDir())
	snapshot, err := DecodeConfig([]byte(raw))
	if err != nil || len(snapshot.Sessions) != 1 {
		t.Fatal("explicit Qwen host declaration refused")
	}
	d := snapshot.Sessions[0]
	if d.Harness != "qwen" || d.IsContainer() || !validDigest(d.Revision) || !reflect.DeepEqual(d.Command, []string{"example-harness", "literal-argument"}) || !reflect.DeepEqual(d.CommandRestart, []string{"example-harness", "restart-argument"}) {
		t.Fatal("harness admission changed the declared command or runtime")
	}
	return d
}

func TestHarnessAdmissionQwenHostPreservesExplicitCommandsAndStrictNames(t *testing.T) {
	d := qwenHostDeclaration(t)
	for _, harness := range []string{"qwen", "claude-code", "codex", "ace-cli", "other"} {
		d.Harness = harness
		if ValidateDeclaration(d) != nil {
			t.Fatal("known host harness refused")
		}
	}
	for _, harness := range []string{"", "Qwen", "qwen ", " qwen", "qwen-alias", "unsupported"} {
		d.Harness = harness
		if ValidateDeclaration(d) == nil {
			t.Fatal("unknown or normalized harness label admitted")
		}
	}
	// The host label adds no container credential/transcript layout.
	d.Harness = "qwen"
	d.Runtime = &RuntimeSpec{Kind: RuntimeContainer, Image: ContainerImagePrefix + "sample:fixture"}
	d.Cwd, d.CommandRestart = ContainerWorkRoot, nil
	if ValidateDeclaration(d) == nil {
		t.Fatal("host-only harness acquired unsupported container admission")
	}
	if config, ok := HarnessConfigFor("qwen"); ok || config.Dir != "" || len(config.Persist) != 0 {
		t.Fatal("Qwen admission invented a container credential or transcript path")
	}
}

func TestHarnessAdmissionQwenDecodedHostStartsBoundedObserver(t *testing.T) {
	d := qwenHostDeclaration(t)
	h, _ := holderFixture()
	h.declaration = d
	h.state.Name, h.state.DeclarationRevision = d.Name, d.Revision
	h.state.ChildGeneration = 0
	var argvSeen []string
	h.spawn = func(_ Declaration, argv, _ []string, _ uint64) (holderChild, error) {
		argvSeen = append([]string(nil), argv...)
		return &screenWaitingChild{newFakeChild()}, nil
	}
	t.Cleanup(func() {
		if h.terminal != nil {
			h.terminal.stop()
		}
		if h.readCancel != nil {
			h.readCancel()
			<-h.readDone
		}
		h.retireObservation("fixture_retired")
	})
	if err := h.startChild(); err != nil || h.screen == nil || h.screen.harness != "qwen" || h.screenChild != h.state.ChildGeneration {
		t.Fatal("decoded Qwen host did not reach the generation-bound observer")
	}
	if !reflect.DeepEqual(argvSeen, []string{"/bin/example-harness", "literal-argument"}) {
		t.Fatal("holder invented a vendor command, login or resume argument")
	}
	// These are synthetic layout fixtures, not a claim about native vendor UI.
	holderFrame(t, h, "synthetic draft")
	if sample := h.inputStatus(); sample.InputState != "draft" {
		t.Fatal("Qwen-labelled host lost recognized synthetic draft layout")
	}
	snapshot, err := h.screenSnapshot()
	if err != nil || !strings.Contains(snapshot.Text, "synthetic draft") {
		t.Fatal("Qwen-labelled host lost explicit bounded screen output")
	}
	holderFrame(t, h, "")
	if sample := h.inputStatus(); sample.InputState != "empty" {
		t.Fatal("untyped synthetic empty frame was not recognized")
	}
	h.screenOutput(outputPart{generation: h.state.ChildGeneration, data: []byte("\x1b[2J\x1b[Hunrecognized fixture layout")})
	if sample := h.inputStatus(); sample.InputState != "unknown" {
		t.Fatal("unrecognized Qwen layout became a prompt or idle claim")
	}
	viewer := testViewer(strings.Repeat("a", 32), false)
	h.viewers[viewer.id], h.controller = viewer, viewer.id
	input := frame("input")
	input.Data = []byte("synthetic pending text\r")
	if reply := h.viewerOperation(holderRequest{viewer: viewer, frame: input}); reply.err != nil {
		t.Fatal("fixture input admission failed")
	}
	h.recordDelivery(nextInputDelivery(t, h.terminal))
	holderFrame(t, h, "")
	if sample := h.inputStatus(); sample.InputState != "unknown" || sample.UnconfirmedInputBytes != uint64(len(input.Data)) || sample.DraftSince == nil {
		t.Fatal("Qwen label or complete write and empty redraw cleared input uncertainty")
	}
}
