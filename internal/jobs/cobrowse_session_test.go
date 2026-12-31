package jobs

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func runSession(t *testing.T, payload map[string]string) ([]byte, error) {
	t.Helper()
	h := NewCobrowseSessionHandler()
	return h.Execute(JobContext{}, &nexus.Job{ID: "test", Type: "COBROWSE_SESSION", Payload: payload})
}

func TestCobrowseSession_MissingAction(t *testing.T) {
	_, err := runSession(t, map[string]string{})
	if err == nil {
		t.Fatal("expected error for missing action")
	}
}

func TestCobrowseSession_AdvertisesEgressGuard(t *testing.T) {
	out, err := runSession(t, map[string]string{"action": "capabilities"})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Features []string `json:"features"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	for _, feature := range got.Features {
		if feature == "egress_guard" {
			return
		}
	}
	t.Fatalf("egress_guard missing from capabilities: %v", got.Features)
}

func TestCobrowseSession_ReportsProfileIsolation(t *testing.T) {
	out, err := runSession(t, map[string]string{"action": "capabilities"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	// The pipe alone does not isolate a profile from the node's own user, so
	// the platform must keep showing its warning.
	if got["profile_isolation"] != "none" {
		t.Fatalf("profile_isolation = %v, want none", got["profile_isolation"])
	}
}

func TestCobrowseSession_UnknownAction(t *testing.T) {
	_, err := runSession(t, map[string]string{"action": "frobnicate"})
	if err == nil {
		t.Fatal("expected error for unknown action")
	}
}

func TestCobrowseSession_ActionResultRejectsMissingOrInvalidKey(t *testing.T) {
	for _, payload := range []map[string]string{
		{"action": CobrowseSessionActionResult, "session_id": "cb-missing"},
		{"action": CobrowseSessionActionResult, "session_id": "cb-missing", "action_id": "bad/key"},
		{"action": CobrowseSessionActionClick, "session_id": "cb-missing", "action_id": "bad/key", "selector": "#go"},
		{"action": CobrowseSessionActionType, "session_id": "cb-missing", "action_id": "key-1", "text": "private"},
	} {
		if _, err := runSession(t, payload); err == nil {
			t.Fatalf("unsafe action id accepted: %v", payload["action"])
		}
	}
}

func TestCobrowseSession_ScriptedWritesAcceptReplayKey(t *testing.T) {
	for _, action := range []string{
		CobrowseSessionActionNavigate, CobrowseSessionActionType,
		CobrowseSessionActionSelect, CobrowseSessionActionKey,
		CobrowseSessionActionScroll, CobrowseSessionActionSetFileInput,
	} {
		_, err := runSession(t, map[string]string{
			"action": action, "session_id": "missing", "action_id": "write-1",
			"text": "private typed text",
		})
		if err == nil || !strings.Contains(err.Error(), "no such browser session") {
			t.Fatalf("%s did not enter replay path: %v", action, err)
		}
		if err != nil && strings.Contains(err.Error(), "private typed text") {
			t.Fatalf("%s leaked typed text: %v", action, err)
		}
	}
	for _, action := range []string{CobrowseSessionActionScreenshot, CobrowseSessionActionExtract} {
		_, err := runSession(t, map[string]string{"action": action, "session_id": "missing", "action_id": "read-1"})
		if err == nil || !strings.Contains(err.Error(), "action_id is unsupported") {
			t.Fatalf("%s accepted a replay key: %v", action, err)
		}
	}
	out, err := runSession(t, map[string]string{"action": "capabilities"})
	if err != nil || !strings.Contains(string(out), platform.CobrowseActionReplayV1) {
		t.Fatalf("replay capability missing: %s, %v", out, err)
	}
}

// Status without a session_id lists sessions and is always answerable, even with
// none running: it returns a JSON object with a (possibly empty) "sessions" array.
// This is the queryable-state contract.
func TestCobrowseSession_StatusListIsAlwaysAnswerable(t *testing.T) {
	out, err := runSession(t, map[string]string{"action": CobrowseSessionActionStatus})
	if err != nil {
		t.Fatalf("status list should not error: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("status output not JSON: %v", err)
	}
	if _, ok := got["sessions"]; !ok {
		t.Errorf("status list should carry a 'sessions' field, got %v", got)
	}
}

// The status list also states what a session needs on this OS, so a node with
// no browser installed still answers what is missing (citadel-cli#1548).
func TestCobrowseSession_StatusListStatesHostRequirements(t *testing.T) {
	out, err := runSession(t, map[string]string{"action": CobrowseSessionActionStatus})
	if err != nil {
		t.Fatalf("status list should not error: %v", err)
	}
	var got struct {
		Host *platform.CobrowseHost `json:"host"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("status output not JSON: %v", err)
	}
	if got.Host == nil {
		t.Fatalf("status list should carry a 'host' block, got %s", out)
	}
	want := platform.CobrowseHostInfo()
	if got.Host.OS != want.OS || got.Host.Runner != want.Runner || len(got.Host.Requirements) == 0 {
		t.Errorf("host = %+v, want %+v", *got.Host, want)
	}
}

func TestCobrowseSession_StatusUnknownID(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionStatus,
		"session_id": "cb-nope",
	})
	if err == nil {
		t.Fatal("expected error for unknown session id")
	}
}

func TestCobrowseSession_ThumbnailRequiresSession(t *testing.T) {
	if _, err := runSession(t, map[string]string{
		"action": CobrowseSessionActionStatus, "thumbnail": "true",
	}); err == nil || !strings.Contains(err.Error(), "session_id") {
		t.Fatalf("thumbnail without session id: %v", err)
	}
	if _, err := runSession(t, map[string]string{
		"action": CobrowseSessionActionStatus, "thumbnail": "perhaps",
	}); err == nil || !strings.Contains(err.Error(), "thumbnail") {
		t.Fatalf("invalid thumbnail option: %v", err)
	}
}

func TestCobrowseSession_StatusTargetRequiresThumbnail(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action": CobrowseSessionActionStatus, "session_id": "missing", "target_id": "page-a",
	})
	if err == nil || !strings.Contains(err.Error(), "target_id is not supported") {
		t.Fatalf("status accepted target without thumbnail: %v", err)
	}
	_, err = runSession(t, map[string]string{
		"action": CobrowseSessionActionStatus, "session_id": "missing",
		"target_id": "page-a", "thumbnail": "true",
	})
	if err == nil || !strings.Contains(err.Error(), "no such browser session") {
		t.Fatalf("thumbnail target did not reach status lookup: %v", err)
	}
}

func TestCobrowseSession_ListDownloadsRequiresLiveSession(t *testing.T) {
	if _, err := runSession(t, map[string]string{"action": CobrowseSessionActionListDownloads}); err == nil || !strings.Contains(err.Error(), "session_id") {
		t.Fatalf("missing session id: %v", err)
	}
	if _, err := runSession(t, map[string]string{"action": CobrowseSessionActionListDownloads, "session_id": "missing"}); !errors.Is(err, platform.ErrNotStarted) {
		t.Fatalf("unknown session: %v", err)
	}
}

func TestCobrowseSession_DownloadActionsRequireIDs(t *testing.T) {
	for _, action := range []string{CobrowseSessionActionReadDownload, CobrowseSessionActionDeleteDownload} {
		for _, payload := range []map[string]string{{"action": action}, {"action": action, "session_id": "missing"}} {
			if _, err := runSession(t, payload); err == nil || !strings.Contains(err.Error(), "download_id") {
				t.Fatalf("%s accepted missing id: %v", action, err)
			}
		}
	}
	if _, err := runSession(t, map[string]string{"action": CobrowseSessionActionStart, "download": "unknown"}); err == nil || !strings.Contains(err.Error(), "download policy") {
		t.Fatalf("unsupported download policy: %v", err)
	}
}

// A start that names a persistent profile MUST fail closed when no pin is supplied:
// it must never silently fall back to a throwaway (logged-out) session. This is the
// "absent PIN fails closed" acceptance criterion at the job entry point. The guard
// fires before any vault unlock, so no configured vault is needed here. Mutation
// check: a refactor that falls back to StartSession(url) on an absent pin loses the
// "pin" phrase this asserts.
func TestCobrowseSession_StartWithProfileRequiresPIN(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":  CobrowseSessionActionStart,
		"profile": "my-account",
		"url":     "https://example.com",
	})
	if err == nil {
		t.Fatal("expected fail-closed error when a profile is named without a pin")
	}
	if !strings.Contains(err.Error(), "pin") {
		t.Errorf("error should cite the missing pin, got %v", err)
	}
}

func TestCobrowseSession_ResetRequiresProfile(t *testing.T) {
	_, err := runSession(t, map[string]string{"action": CobrowseSessionActionReset})
	if err == nil {
		t.Fatal("expected error when reset has no profile field")
	}
}

func TestCobrowseSession_StopRequiresID(t *testing.T) {
	_, err := runSession(t, map[string]string{"action": CobrowseSessionActionStop})
	if err == nil {
		t.Fatal("expected error when stop has no session_id")
	}
}

// Stopping an unknown session is a no-op (not an error) so a double-stop from the
// backend does not fail the job.
func TestCobrowseSession_StopUnknownIsNoOp(t *testing.T) {
	out, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionStop,
		"session_id": "cb-does-not-exist",
	})
	if err != nil {
		t.Fatalf("stop of unknown session should be a no-op, got %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("stop output not JSON: %v", err)
	}
	if got["stopped"] != "cb-does-not-exist" {
		t.Errorf("stop should echo the id, got %v", got)
	}
}

// ---------------------------------------------------------------------------
// #978 session-scoped CDP actions: payload-shape validation and dispatch. None
// of these reach a real browser (they all use an unknown session_id, which the
// manager rejects before any CDP call), so they are hermetic -- exactly the
// same "no such browser session" contract status/stop already use above.
// ---------------------------------------------------------------------------

func wantUnknownSessionErr(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error for an unknown session_id")
	}
	if !strings.Contains(err.Error(), "no such browser session") {
		t.Errorf("expected a 'no such browser session' error, got %v", err)
	}
}

func TestCobrowseSession_NavigateRequiresSessionID(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action": CobrowseSessionActionNavigate,
		"url":    "https://example.com",
	})
	if err == nil {
		t.Fatal("expected error when navigate has no session_id")
	}
}

func TestCobrowseSession_NavigateRequiresURL(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionNavigate,
		"session_id": "cb-does-not-exist",
	})
	if err == nil {
		t.Fatal("expected error when navigate has no url")
	}
	if strings.Contains(err.Error(), "no such browser session") {
		t.Errorf("missing-url should be caught before the session lookup, got %v", err)
	}
}

func TestCobrowseSession_NavigateUnknownSession(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionNavigate,
		"session_id": "cb-does-not-exist",
		"url":        "https://example.com",
	})
	wantUnknownSessionErr(t, err)
}

func TestCobrowseSession_ScreenshotRequiresSessionID(t *testing.T) {
	_, err := runSession(t, map[string]string{"action": CobrowseSessionActionScreenshot})
	if err == nil {
		t.Fatal("expected error when screenshot has no session_id")
	}
}

func TestCobrowseSession_ScreenshotUnknownSession(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionScreenshot,
		"session_id": "cb-does-not-exist",
	})
	wantUnknownSessionErr(t, err)
}

func TestCobrowseSession_ClickRequiresSessionID(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":   CobrowseSessionActionClick,
		"selector": "#btn",
	})
	if err == nil {
		t.Fatal("expected error when click has no session_id")
	}
}

func TestCobrowseSession_FrameActionsRejectInvalidFrameBeforeSessionLookup(t *testing.T) {
	for _, payload := range []map[string]string{
		{"action": CobrowseSessionActionClick, "session_id": "missing", "frame": " ", "selector": "#go"},
		{"action": CobrowseSessionActionType, "session_id": "missing", "frame": " ", "selector": "#answer", "text": "x"},
		{"action": CobrowseSessionActionSelect, "session_id": "missing", "frame": " ", "selector": "#choice", "value": "b"},
	} {
		_, err := runSession(t, payload)
		if err == nil || !strings.Contains(err.Error(), "invalid iframe") {
			t.Fatalf("action %q did not validate its frame: %v", payload["action"], err)
		}
	}
}

func TestCobrowseSession_FrameTargetRejectsCoordinates(t *testing.T) {
	for _, action := range []string{CobrowseSessionActionClick, CobrowseSessionActionInspectTarget} {
		_, err := runSession(t, map[string]string{
			"action": action, "session_id": "missing", "frame": "0", "x": "1", "y": "2",
		})
		if err == nil || !strings.Contains(err.Error(), "requires a selector without coordinates") {
			t.Fatalf("%s accepted coordinates with a frame: %v", action, err)
		}
	}
}

// A malformed token on a frame click is refused, never treated as no token.
func TestCobrowseSession_FrameClickChecksItsTargetToken(t *testing.T) {
	for _, token := range []string{"", "abc", strings.Repeat("z", 64)} {
		_, err := runSession(t, map[string]string{
			"action": CobrowseSessionActionClick, "session_id": "missing", "frame": "0", "selector": "#go",
			"expected_target_token": token,
		})
		if !errors.Is(err, platform.ErrTargetChanged) {
			t.Fatalf("token %q: %v", token, err)
		}
	}
}

func TestCobrowseSession_InspectTargetRequiresAResolvedAddress(t *testing.T) {
	for _, payload := range []map[string]string{
		{"action": CobrowseSessionActionInspectTarget, "selector": "#go"},
		{"action": CobrowseSessionActionInspectTarget, "session_id": "missing"},
		{"action": CobrowseSessionActionInspectTarget, "session_id": "missing", "selector": "#go", "x": "1", "y": "2"},
	} {
		if _, err := runSession(t, payload); err == nil || strings.Contains(err.Error(), "no such browser session") {
			t.Fatalf("payload %v was not refused before browser lookup: %v", payload, err)
		}
	}
	_, err := runSession(t, map[string]string{
		"action": CobrowseSessionActionInspectTarget, "session_id": "missing", "selector": "#go",
	})
	wantUnknownSessionErr(t, err)
}

func TestCobrowseSession_GuardedClickMissingTokenFailsClosed(t *testing.T) {
	for _, token := range []string{"", "not-a-token"} {
		_, err := runSession(t, map[string]string{
			"action": CobrowseSessionActionClick, "session_id": "missing", "selector": "#go",
			"expected_target_token": token,
		})
		if !errors.Is(err, platform.ErrTargetChanged) {
			t.Fatalf("token %q: got %v, want target refusal", token, err)
		}
	}
}

func TestTargetProbeResultExplicitSafeAssertions(t *testing.T) {
	token := strings.Repeat("a", 64)
	base := platform.TargetInfo{Resolved: true, GuardToken: token, PageURL: "https://alice.github.io/start"}
	link := base
	link.Tag, link.Name, link.Href = "a", "Next", "https://alice.github.io/next"
	link.Actionable, link.PlainLink, link.GuardPoint = true, true, true
	for _, tc := range []struct {
		name string
		info platform.TargetInfo
		want bool
	}{
		{"plain link", link, true},
		{"text entry", func() platform.TargetInfo { v := base; v.Tag = "input"; v.Entry = true; v.NativeEntry = true; return v }(), false},
		{"native disclosure", func() platform.TargetInfo { v := base; v.Tag = "summary"; v.NativeToggle = true; return v }(), false},
		{"role marker", func() platform.TargetInfo { v := base; v.Tag = "button"; v.Role = "tab"; return v }(), false},
		{"script link", func() platform.TargetInfo { v := link; v.LinkScript = true; return v }(), false},
		{"shadow link", func() platform.TargetInfo { v := link; v.ShadowUnsafe = true; return v }(), false},
		{"nested link", func() platform.TargetInfo { v := link; v.PlainLink = false; return v }(), false},
		{"missing hit point", func() platform.TargetInfo { v := link; v.GuardPoint = false; return v }(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := targetProbeResult(tc.info, "click")
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			if got["guard_token"] != token {
				t.Fatalf("missing guard token: %v", got)
			}
			for _, key := range []string{"top_level_get", "in_form", "actionable"} {
				value, exists := got[key]
				if tc.want {
					if key == "top_level_get" && value != true {
						t.Fatalf("missing safe GET assertion: %v", got)
					}
					if key == "in_form" && value != false {
						t.Fatalf("missing form assertion: %v", got)
					}
				} else if exists && value == false {
					t.Fatalf("%s asserted false for an unsafe target: %v", key, got)
				} else if exists && key == "top_level_get" {
					t.Fatalf("unsafe GET assertion: %v", got)
				}
			}
		})
	}
	unknown, err := targetProbeResult(platform.TargetInfo{PageURL: base.PageURL}, "click")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(unknown, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"guard_token", "actionable", "in_form", "top_level_get"} {
		if _, exists := got[key]; exists {
			t.Fatalf("unknown target asserted %s: %v", key, got)
		}
	}
}

func TestCobrowseSession_ClickRequiresSelectorOrCoords(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionClick,
		"session_id": "cb-does-not-exist",
	})
	if err == nil {
		t.Fatal("expected error when click has neither selector nor x/y")
	}
	if strings.Contains(err.Error(), "no such browser session") {
		t.Errorf("missing-selector-and-coords should be caught before the session lookup, got %v", err)
	}
}

func TestCobrowseSession_ClickRequiresBothCoords(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionClick,
		"session_id": "cb-does-not-exist",
		"x":          "10",
	})
	if err == nil {
		t.Fatal("expected error when click has 'x' but not 'y'")
	}
}

func TestCobrowseSession_ClickRejectsNonNumericCoords(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionClick,
		"session_id": "cb-does-not-exist",
		"x":          "not-a-number",
		"y":          "10",
	})
	if err == nil {
		t.Fatal("expected error for a non-numeric 'x'")
	}
}

func TestCobrowseSession_ClickUnknownSessionBySelector(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionClick,
		"session_id": "cb-does-not-exist",
		"selector":   "#btn",
	})
	wantUnknownSessionErr(t, err)
}

func TestCobrowseSession_ClickUnknownSessionByCoords(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionClick,
		"session_id": "cb-does-not-exist",
		"x":          "10",
		"y":          "20",
	})
	wantUnknownSessionErr(t, err)
}

func TestCobrowseSession_TypeRequiresSessionID(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action": CobrowseSessionActionType,
		"text":   "hello",
	})
	if err == nil {
		t.Fatal("expected error when type has no session_id")
	}
}

func TestCobrowseSession_TypeRequiresText(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionType,
		"session_id": "cb-does-not-exist",
	})
	if err == nil {
		t.Fatal("expected error when type has no text")
	}
	if strings.Contains(err.Error(), "no such browser session") {
		t.Errorf("missing-text should be caught before the session lookup, got %v", err)
	}
}

func TestCobrowseSession_TypeUnknownSession(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionType,
		"session_id": "cb-does-not-exist",
		"text":       "hello",
	})
	wantUnknownSessionErr(t, err)
}

func TestCobrowseSession_ExtractRequiresSessionID(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":   CobrowseSessionActionExtract,
		"selector": "a",
	})
	if err == nil {
		t.Fatal("expected error when extract has no session_id")
	}
}

func TestCobrowseSession_ExtractRequiresSelector(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionExtract,
		"session_id": "cb-does-not-exist",
	})
	if err == nil {
		t.Fatal("expected error when extract has no selector")
	}
	if strings.Contains(err.Error(), "no such browser session") {
		t.Errorf("missing-selector should be caught before the session lookup, got %v", err)
	}
}

func TestCobrowseSession_ExtractUnknownSession(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionExtract,
		"session_id": "cb-does-not-exist",
		"selector":   "a",
	})
	wantUnknownSessionErr(t, err)
}

func TestCobrowseSession_ExtractRejectsInvalidMaxChars(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionExtract,
		"session_id": "cb-does-not-exist",
		"selector":   "a",
		"max_chars":  "not-a-number",
	})
	if err == nil {
		t.Fatal("expected an error for a non-numeric max_chars")
	}
	if !strings.Contains(err.Error(), "max_chars") {
		t.Fatalf("error should name max_chars, got %v", err)
	}
	if strings.Contains(err.Error(), "no such browser session") {
		t.Errorf("max_chars should be validated before the session lookup, got %v", err)
	}
}

func TestCobrowseSession_ExtractAcceptsAndForwardsMaxChars(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionExtract,
		"session_id": "cb-does-not-exist",
		"selector":   "a",
		"max_chars":  "128",
	})
	// A valid bound reaches the manager; the missing session is then reported.
	wantUnknownSessionErr(t, err)
}

func TestCobrowseSession_ExtractParsesAttrsList(t *testing.T) {
	got := parseAttrNames(" href , id ,, class")
	want := []string{"href", "id", "class"}
	if len(got) != len(want) {
		t.Fatalf("parseAttrNames = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("parseAttrNames[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if parseAttrNames("") != nil {
		t.Errorf("parseAttrNames(\"\") should be nil, got %v", parseAttrNames(""))
	}
}

func TestCobrowseSession_HandoffRequiresSessionID(t *testing.T) {
	_, err := runSession(t, map[string]string{"action": CobrowseSessionActionHandoff})
	if err == nil {
		t.Fatal("expected error when handoff has no session_id")
	}
}

func TestCobrowseSession_HandoffUnknownSession(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionHandoff,
		"session_id": "cb-does-not-exist",
	})
	wantUnknownSessionErr(t, err)
}

func TestCobrowseSession_ResumeRequiresSessionID(t *testing.T) {
	_, err := runSession(t, map[string]string{"action": CobrowseSessionActionResume})
	if err == nil {
		t.Fatal("expected error when resume has no session_id")
	}
}

func TestCobrowseSession_ResumeUnknownSession(t *testing.T) {
	_, err := runSession(t, map[string]string{
		"action":     CobrowseSessionActionResume,
		"session_id": "cb-does-not-exist",
	})
	wantUnknownSessionErr(t, err)
}

// TestCobrowseSession_PinNeverLoggedForNewActions is the #978 acceptance
// criterion: none of the six new session-scoped actions read, log, or echo a
// "pin" field, even when a caller mistakenly (or maliciously) supplies one --
// these actions operate on an already-running, already-unlocked session
// located by session_id, so pin handling is simply not in scope for them.
// Drives every new action with a sentinel pin value and asserts it never
// appears in the returned error OR in anything logged via LogFn -- the same
// two surfaces the shipped start/reset/stop actions are already held to.
func TestCobrowseSession_PinNeverLoggedForNewActions(t *testing.T) {
	const sentinelPin = "SUPER-SECRET-PIN-VALUE"

	actions := []map[string]string{
		{"action": CobrowseSessionActionNavigate, "session_id": "cb-nope", "url": "https://example.com"},
		{"action": CobrowseSessionActionScreenshot, "session_id": "cb-nope"},
		{"action": CobrowseSessionActionClick, "session_id": "cb-nope", "selector": "#btn"},
		{"action": CobrowseSessionActionType, "session_id": "cb-nope", "text": "hello"},
		{"action": CobrowseSessionActionExtract, "session_id": "cb-nope", "selector": "a"},
		{"action": CobrowseSessionActionHandoff, "session_id": "cb-nope"},
		{"action": CobrowseSessionActionResume, "session_id": "cb-nope"},
	}

	for _, payload := range actions {
		t.Run(payload["action"], func(t *testing.T) {
			p := map[string]string{"pin": sentinelPin}
			for k, v := range payload {
				p[k] = v
			}

			var logged []string
			h := NewCobrowseSessionHandler()
			ctx := JobContext{LogFn: func(level, msg string) {
				logged = append(logged, msg)
			}}
			_, err := h.Execute(ctx, &nexus.Job{ID: "test", Type: "COBROWSE_SESSION", Payload: p})

			if err != nil && strings.Contains(err.Error(), sentinelPin) {
				t.Errorf("pin leaked into error: %v", err)
			}
			for _, line := range logged {
				if strings.Contains(line, sentinelPin) {
					t.Errorf("pin leaked into log line: %q", line)
				}
			}
		})
	}
}

func TestSessionStatusResultCarriesURLAndTitle(t *testing.T) {
	out, err := sessionStatusResult(platform.CobrowseSessionStatus{ID: "cb-1", URL: "https://example.com/final", Title: "Final"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["url"] != "https://example.com/final" || got["title"] != "Final" {
		t.Fatalf("result = %s", out)
	}
}

func TestCobrowseSession_FormSchemaRequiresLiveSession(t *testing.T) {
	if _, err := runSession(t, map[string]string{"action": CobrowseSessionActionFormSchema}); err == nil || !strings.Contains(err.Error(), "session_id") {
		t.Fatalf("missing session ID accepted: %v", err)
	}
	if _, err := runSession(t, map[string]string{"action": CobrowseSessionActionFormSchema, "session_id": "missing"}); err == nil || !strings.Contains(err.Error(), "no such browser session") {
		t.Fatalf("unknown session accepted: %v", err)
	}
	if _, err := runSession(t, map[string]string{"action": CobrowseSessionActionFormSchema, "session_id": "missing", "target_id": "other"}); err == nil || !strings.Contains(err.Error(), "target_id is not supported") {
		t.Fatalf("form schema target ID accepted: %v", err)
	}
	out, err := runSession(t, map[string]string{"action": "capabilities"})
	if err != nil || !strings.Contains(string(out), "cobrowse.form_schema.v1") || strings.Contains(string(out), "cobrowse.form_fill.v1") {
		t.Fatalf("schema-only capability missing: %s, %v", out, err)
	}
}

func TestCobrowseSession_SnapshotValidation(t *testing.T) {
	for _, tc := range []struct {
		payload map[string]string
		want    string
	}{
		{map[string]string{}, "session_id"},
		{map[string]string{"session_id": "missing"}, "no such browser session"},
		{map[string]string{"session_id": "missing", "target_id": "other"}, "target_id is not supported"},
		{map[string]string{"session_id": "missing", "frame": "0"}, "frame is not supported"},
	} {
		tc.payload["action"] = CobrowseSessionActionSnapshot
		if _, err := runSession(t, tc.payload); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q", tc.payload, err, tc.want)
		}
	}
}

func TestCobrowseSession_FindTextValidation(t *testing.T) {
	for _, tc := range []struct {
		payload map[string]string
		want    string
	}{
		{map[string]string{"text": "Save"}, "session_id"},
		{map[string]string{"session_id": "missing"}, "requires 'text'"},
		{map[string]string{"session_id": "missing", "text": "Save"}, "no such browser session"},
		{map[string]string{"session_id": "missing", "text": "Save", "exact": "yes"}, "'exact' must be"},
		{map[string]string{"session_id": "missing", "text": "Save", "target_id": "other"}, "target_id is not supported"},
		{map[string]string{"session_id": "missing", "text": "Save", "frame": "0"}, "frame is not supported"},
	} {
		tc.payload["action"] = CobrowseSessionActionFindText
		if _, err := runSession(t, tc.payload); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q", tc.payload, err, tc.want)
		}
	}
}
