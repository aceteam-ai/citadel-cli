package localcobrowse

import (
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func editableTarget() *platform.TargetInfo {
	t := el(func(t *platform.TargetInfo) {
		t.Tag, t.Entry, t.Editable, t.Name = "input", true, true, "Email"
	})
	return &t
}

func actionCalls(fb *fakeBrowser) []string {
	var out []string
	for _, c := range fb.calls {
		if strings.HasPrefix(c, "type") || strings.HasPrefix(c, "key") {
			out = append(out, c)
		}
	}
	return out
}

func eventsOf(events *[]Event, action, outcome string) []Event {
	var out []Event
	for _, e := range *events {
		if e.Action == action && (outcome == "" || e.Outcome == outcome) {
			out = append(out, e)
		}
	}
	return out
}

func TestTypeWithSelectorAndClearReachesBrowserAndAudit(t *testing.T) {
	svc, fb, events, id := startGranted(t, nil)
	fb.target = editableTarget()

	res, err := svc.TypeWith(ctx, id, "", "#email", true, "fill")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Dispatched {
		t.Fatal("type with clear was not dispatched")
	}
	if got := actionCalls(fb); len(got) != 1 || got[0] != "type #email clear" {
		t.Fatalf("browser calls = %v", got)
	}
	ev := eventsOf(events, "type", "ok")
	if len(ev) != 1 {
		t.Fatalf("type events = %+v", *events)
	}
	if ev[0].Selector != "#email" || !ev[0].Cleared || ev[0].TextLen != 0 || ev[0].Label != "Email" {
		t.Fatalf("audit event = %+v", ev[0])
	}
}

func TestTypeWithRefusesBeforeDispatch(t *testing.T) {
	svc, fb, events, id := startGranted(t, nil)
	fb.target = editableTarget()

	if _, err := svc.TypeWith(ctx, id, "", "", false, "g"); !errors.Is(err, platform.ErrTypeEmptyText) {
		t.Fatalf("empty text without clear: %v", err)
	}
	if _, err := svc.TypeWith(ctx, id, "x", strings.Repeat("a", platform.MaxCobrowseSelectorLen+1), false, "g"); !errors.Is(err, platform.ErrSelectorTooLong) {
		t.Fatalf("long selector: %v", err)
	}
	if _, err := svc.TypeWith(ctx, id, "x", "#email", true, "g"); err != nil {
		t.Fatalf("valid type: %v", err)
	}
	if got := actionCalls(fb); len(got) != 1 {
		t.Fatalf("refused types reached the browser: %v", got)
	}
	for _, e := range eventsOf(events, "type", "refused") {
		if e.Outcome != "refused" {
			t.Fatalf("refusal not audited: %+v", e)
		}
	}
}

func TestTypeWithRefusesHiddenPasswordAndNonEditableSelectors(t *testing.T) {
	for name, mod := range map[string]func(*platform.TargetInfo){
		"hidden": func(t *platform.TargetInfo) { t.Hidden = true },
		"sensitive": func(t *platform.TargetInfo) {
			t.InputType, t.Sensitive = "password", true
		},
		"not editable": func(t *platform.TargetInfo) { t.Editable = false },
	} {
		t.Run(name, func(t *testing.T) {
			svc, fb, events, id := startGranted(t, nil)
			tt := editableTarget()
			mod(tt)
			fb.target = tt
			if _, err := svc.TypeWith(ctx, id, "x", "#email", false, "g"); !errors.Is(err, ErrTypeTargetRefused) {
				t.Fatalf("err = %v", err)
			}
			if got := actionCalls(fb); len(got) != 0 {
				t.Fatalf("refused type reached the browser: %v", got)
			}
			if ev := eventsOf(events, "type", "refused"); len(ev) != 1 || ev[0].Selector != "#email" {
				t.Fatalf("refusal not audited: %+v", ev)
			}
		})
	}
}

func TestKeyWithRefusedChordCostsNoBudget(t *testing.T) {
	svc, fb, events, id := startGranted(t, func(c *Config) { c.WritesPerMinute = 1 })

	if _, err := svc.KeyWith(ctx, id, "v", platform.ModCtrl, "g"); !errors.Is(err, platform.ErrKeyChordNotAllowed) {
		t.Fatalf("clipboard chord: %v", err)
	}
	if got := actionCalls(fb); len(got) != 0 {
		t.Fatalf("refused chord reached the browser: %v", got)
	}
	if ev := eventsOf(events, "key", "refused"); len(ev) != 1 || ev[0].Modifiers != platform.ModCtrl {
		t.Fatalf("refusal not audited: %+v", ev)
	}
	// The one allowed write in this minute is still available.
	if _, err := svc.KeyWith(ctx, id, "a", platform.ModCtrl, "g"); err != nil {
		t.Fatalf("allowed chord after a refusal: %v", err)
	}
	if got := actionCalls(fb); len(got) != 1 || got[0] != "key a modifiers 2" {
		t.Fatalf("browser calls = %v", got)
	}
	ev := eventsOf(events, "key", "ok")
	if len(ev) != 1 || ev[0].Modifiers != platform.ModCtrl {
		t.Fatalf("ok event = %+v", ev)
	}
}

// An approval for Enter is not an approval for Shift+Enter, and vice versa:
// the modifier mask is in the fingerprint and in the dispatched action.
func TestApprovedEnterIsNotRedeemedAsShiftEnter(t *testing.T) {
	svc, fb, events, id := startGranted(t, nil)
	composer := el(func(t *platform.TargetInfo) {
		t.Tag, t.Entry, t.Composer, t.Editable = "textarea", true, true, true
	})
	fb.target = &composer

	if _, err := svc.KeyWith(ctx, id, "Enter", platform.ModShift, "g"); !errors.Is(err, ErrCommitApprovalRequired) {
		t.Fatalf("Shift+Enter in a textarea must ask: %v", err)
	}
	shiftView := pendingView(t, svc, id)
	if err := svc.ApproveCommit(ctx, id, shiftView.ID); err != nil {
		t.Fatal(err)
	}
	if got := actionCalls(fb); len(got) != 1 || got[0] != "key Enter modifiers 8" {
		t.Fatalf("approved Shift+Enter calls = %v", got)
	}

	fb.calls = nil
	if _, err := svc.KeyWith(ctx, id, "Enter", 0, "g"); !errors.Is(err, ErrCommitApprovalRequired) {
		t.Fatalf("plain Enter in a textarea must ask: %v", err)
	}
	enterView := pendingView(t, svc, id)
	if err := svc.ApproveCommit(ctx, id, enterView.ID); err != nil {
		t.Fatal(err)
	}
	if got := actionCalls(fb); len(got) != 1 || got[0] != "key Enter" {
		t.Fatalf("approved Enter calls = %v", got)
	}

	prompts := eventsOf(events, "commit_prompt", "")
	if len(prompts) != 2 || prompts[0].Fingerprint == prompts[1].Fingerprint {
		t.Fatalf("modifier masks must have different fingerprints: %+v", prompts)
	}
}

func TestTypeWithRefusesClearingSensitiveFocusedField(t *testing.T) {
	svc, fb, _, id := startGranted(t, nil)
	tt := editableTarget()
	tt.InputType, tt.Sensitive = "password", true
	fb.target = tt
	if _, err := svc.TypeWith(ctx, id, "", "", true, "g"); !errors.Is(err, ErrTypeTargetRefused) {
		t.Fatalf("clear a focused password field: %v", err)
	}
	if got := actionCalls(fb); len(got) != 0 {
		t.Fatalf("refused clear reached the browser: %v", got)
	}
}
