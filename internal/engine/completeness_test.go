package engine

import (
	"reflect"
	"testing"
	"time"
)

// missingChatBackendFacts returns the facts a chat backend (an engine with a
// request Dialect) lacks. A chat backend missing any of them is the "half
// registered" engine citadel #685 describes: dispatchable, but silently absent
// from readiness gating, the warming ETA, VRAM planning or the heartbeat probe.
func missingChatBackendFacts(spec EngineSpec) []string {
	if spec.Dialect == "" {
		return nil
	}
	var missing []string
	if spec.ReadyPath == "" {
		missing = append(missing, "ReadyPath")
	}
	if spec.LoadEstimate <= 0 {
		missing = append(missing, "LoadEstimate")
	}
	if spec.VRAMEstimateMB <= 0 {
		missing = append(missing, "VRAMEstimateMB")
	}
	if !spec.ManagedProbe {
		missing = append(missing, "ManagedProbe")
	}
	if spec.HostPort <= 0 {
		missing = append(missing, "HostPort")
	}
	return missing
}

func TestEveryChatBackendIsFullyRegistered(t *testing.T) {
	for _, e := range Default().All() {
		if missing := missingChatBackendFacts(e.Spec()); len(missing) > 0 {
			t.Errorf("engine %q has a request dialect but no %v", e.Name(), missing)
		}
	}
}

func TestHalfRegisteredChatBackendIsRejected(t *testing.T) {
	half := EngineSpec{Name: "half", Dialect: OpenAIChat, HostPort: 1, ManagedProbe: true}
	got := missingChatBackendFacts(half)
	want := []string{"ReadyPath", "LoadEstimate", "VRAMEstimateMB"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("missingChatBackendFacts(half) = %v, want %v", got, want)
	}
	if got := missingChatBackendFacts(EngineSpec{Name: "tei-like"}); got != nil {
		t.Fatalf("an engine with no dialect needs none of these, got %v", got)
	}
}

func TestReadyPathAndLoadEstimateAccessors(t *testing.T) {
	for _, e := range Default().All() {
		spec := e.Spec()
		path, ok := ReadyPath(e.Name())
		if path != spec.ReadyPath || ok != (spec.ReadyPath != "") {
			t.Errorf("ReadyPath(%q) = (%q, %v), spec has %q", e.Name(), path, ok, spec.ReadyPath)
		}
		if got := LoadEstimate(e.Name()); got != spec.LoadEstimate || got <= 0 {
			t.Errorf("LoadEstimate(%q) = %v, spec has %v", e.Name(), got, spec.LoadEstimate)
		}
	}
	if _, ok := ReadyPath("no-such-engine"); ok {
		t.Error("ReadyPath of an unregistered engine must be absent")
	}
	if got := LoadEstimate("no-such-engine"); got != FallbackLoadEstimate || FallbackLoadEstimate != 60*time.Second {
		t.Errorf("LoadEstimate of an unregistered engine = %v, want %v", got, FallbackLoadEstimate)
	}
}
