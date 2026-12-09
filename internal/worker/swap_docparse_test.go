package worker

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

const gib = uint64(1) << 30

func swapIn(t *testing.T, ctrl *mockSwapController, backend, model string) (SwapOutcome, error) {
	t.Helper()
	ctrl.readyAfterStart = true
	m := newTestManager(ctrl)
	m.waitBudget = 2 * time.Second
	return m.EnsureResident(context.Background(), backend, model)
}

// The planner sizes a swap-in by (engine, model): a 500M node is planned at the
// 500M's budget, not the 2B's. Before this the planner read only the engine
// figure, so the 500M node was refused room it did not need.
func TestSwapSizesDocumentParserByModel(t *testing.T) {
	small := engine.GraniteDoclingModel500M
	large := engine.GraniteDoclingModel2B
	if engine.ModelVRAMEstimateMB("granite-docling", small) >= engine.ModelVRAMEstimateMB("granite-docling", large) {
		t.Fatal("test assumption broken: the 500M estimate is not below the 2B estimate")
	}
	// 8 GiB free: enough for the 500M estimate, not for the 2B estimate.
	free := 8 * gib
	cand := status.PreemptCandidate{Name: "unlimited-ocr", VRAMBytes: 14 * gib, Idle: true}

	t.Run("500M fits without evicting", func(t *testing.T) {
		ctrl := newMockController()
		ctrl.freeVRAM = free
		ctrl.candidates = []status.PreemptCandidate{cand}
		if out, err := swapIn(t, ctrl, "granite-docling", small); err != nil || !out.Ready {
			t.Fatalf("out=%+v err=%v", out, err)
		}
		if got := ctrl.stoppedNames(); len(got) != 0 {
			t.Fatalf("500M evicted %v, want nothing", got)
		}
		if !reflect.DeepEqual(ctrl.models, []string{small}) {
			t.Fatalf("Start models = %v, want [%s]", ctrl.models, small)
		}
	})
	t.Run("2B needs the room", func(t *testing.T) {
		ctrl := newMockController()
		ctrl.freeVRAM = free
		ctrl.candidates = []status.PreemptCandidate{cand}
		if out, err := swapIn(t, ctrl, "granite-docling", large); err != nil || !out.Ready {
			t.Fatalf("out=%+v err=%v", out, err)
		}
		if got := ctrl.stoppedNames(); !reflect.DeepEqual(got, []string{"unlimited-ocr"}) {
			t.Fatalf("2B evicted %v, want [unlimited-ocr]", got)
		}
	})
}

// With a parser and a chat engine both resident, swapping in the other parser
// stops the resident parser first, even though the chat engine is the larger
// idle holder the ordinary ordering would pick.
func TestSwapEvictsResidentParserBeforeChatEngine(t *testing.T) {
	ctrl := newMockController()
	ctrl.freeVRAM = 2 * gib
	ctrl.candidates = []status.PreemptCandidate{
		{Name: "bonsai", VRAMBytes: 16 * gib, Idle: true},
		{Name: "unlimited-ocr", VRAMBytes: 12 * gib, Idle: true},
	}
	// Control: the ordinary plan for this input picks the larger chat engine.
	ordinary := status.PlanPreemption(ctrl.candidates, uint64(engine.ModelVRAMEstimateMB("granite-docling", engine.GraniteDoclingModel2B))*1024*1024, ctrl.freeVRAM)
	if !reflect.DeepEqual(ordinary.Stop, []string{"bonsai"}) {
		t.Fatalf("test assumption broken: ordinary plan = %v", ordinary.Stop)
	}
	if out, err := swapIn(t, ctrl, "granite-docling", engine.GraniteDoclingModel2B); err != nil || !out.Ready {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if got := ctrl.stoppedNames(); !reflect.DeepEqual(got, []string{"unlimited-ocr"}) {
		t.Fatalf("evicted %v, want only the resident parser", got)
	}
}

// When the resident parsers alone cannot free enough, the ordinary plan applies.
func TestSwapFallsBackToOrdinaryPlanWhenPeerParserIsTooSmall(t *testing.T) {
	ctrl := newMockController()
	ctrl.freeVRAM = 2 * gib
	ctrl.candidates = []status.PreemptCandidate{
		{Name: "bonsai", VRAMBytes: 16 * gib, Idle: true},
		{Name: "unlimited-ocr", VRAMBytes: 3 * gib, Idle: true},
	}
	if out, err := swapIn(t, ctrl, "granite-docling", engine.GraniteDoclingModel2B); err != nil || !out.Ready {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if got := ctrl.stoppedNames(); !reflect.DeepEqual(got, []string{"bonsai"}) {
		t.Fatalf("evicted %v, want the ordinary plan [bonsai]", got)
	}
}

// Two parsers stay resident together when VRAM fits both.
func TestSwapKeepsBothParsersWhenVRAMFits(t *testing.T) {
	ctrl := newMockController()
	ctrl.freeVRAM = 40 * gib
	ctrl.candidates = []status.PreemptCandidate{{Name: "unlimited-ocr", VRAMBytes: 14 * gib, Idle: true}}
	if out, err := swapIn(t, ctrl, "granite-docling", engine.GraniteDoclingModel2B); err != nil || !out.Ready {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if got := ctrl.stoppedNames(); len(got) != 0 {
		t.Fatalf("evicted %v, want nothing when both fit", got)
	}
}

// The preference is for document parsers only: swapping in a chat engine keeps
// the ordinary ordering.
func TestSwapPreferenceDoesNotApplyToChatEngines(t *testing.T) {
	ctrl := newMockController()
	ctrl.freeVRAM = 2 * gib
	ctrl.candidates = []status.PreemptCandidate{
		{Name: "unlimited-ocr", VRAMBytes: 30 * gib, Idle: true},
		{Name: "granite-docling", VRAMBytes: 12 * gib, Idle: true},
	}
	// bonsai (a chat engine) needs ~22 GiB: the ordinary plan stops the largest
	// idle holder, which is the unlimited-ocr parser.
	if out, err := swapIn(t, ctrl, "bonsai", "Bonsai-27B"); err != nil || !out.Ready {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if got := ctrl.stoppedNames(); !reflect.DeepEqual(got, []string{"unlimited-ocr"}) {
		t.Fatalf("evicted %v, want [unlimited-ocr]", got)
	}
}
