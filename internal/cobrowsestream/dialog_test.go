package cobrowsestream

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func waitDialog(t *testing.T, conn *websocket.Conn) DialogMessage {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_ = conn.SetReadDeadline(deadline)
		kind, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read dialog: %v", err)
		}
		if kind != websocket.TextMessage {
			continue
		}
		var msg DialogMessage
		if json.Unmarshal(data, &msg) == nil && msg.Type == DialogType && msg.Pending {
			return msg
		}
	}
}

func waitDialogResult(t *testing.T, conn *websocket.Conn) DialogDecisionResult {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_ = conn.SetReadDeadline(deadline)
		kind, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read dialog decision: %v", err)
		}
		if kind != websocket.TextMessage {
			continue
		}
		var msg DialogDecisionResult
		if json.Unmarshal(data, &msg) == nil && msg.Type == DialogDecisionResultType {
			return msg
		}
	}
}

func TestHumanCanAnswerNativeDialogWithoutPageControl(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision string
		accept   bool
		prompt   string
	}{
		{"alert", "accept", true, ""},
		{"confirm", "dismiss", false, ""},
		{"prompt", "accept", true, "typed answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeChrome()
			defer f.close()
			f.startEventMethod = "Page.javascriptDialogOpening"
			f.startEventParams = map[string]any{"type": tc.name, "message": "Continue?", "defaultPrompt": "default"}
			sess := &fakeSession{port: 9222, attachable: true} // human has no page control
			server := newHarness(t, sess, f)
			viewer, _, err := dialViewer(t, server, "cb-1")
			if err != nil {
				t.Fatal(err)
			}
			defer viewer.Close()
			dialog := waitDialog(t, viewer)
			if dialog.DialogType != tc.name || dialog.Message != "Continue?" || !validEffectID(dialog.ID) {
				t.Fatalf("unexpected dialog: %+v", dialog)
			}
			if err := viewer.WriteJSON(InputMessage{Type: InputTypeDialogDecision, DialogID: dialog.ID, Decision: tc.decision, PromptText: tc.prompt}); err != nil {
				t.Fatal(err)
			}
			if result := waitDialogResult(t, viewer); !result.OK || result.Error != "" {
				t.Fatalf("decision result: %+v", result)
			}
			f.mu.Lock()
			commands := append([]map[string]any(nil), f.dialogCommands...)
			f.mu.Unlock()
			if len(commands) != 1 || commands[0]["accept"] != tc.accept {
				t.Fatalf("browser decisions: %+v", commands)
			}
			if tc.prompt != "" && commands[0]["promptText"] != tc.prompt {
				t.Fatalf("prompt text missing: %+v", commands[0])
			}
		})
	}
}

func TestDialogDecisionRejectsStaleIDAndDisconnectDismisses(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	f.startEventMethod = "Page.javascriptDialogOpening"
	f.startEventParams = map[string]any{"type": "confirm", "message": "Continue?"}
	server := newHarness(t, &fakeSession{port: 9222, attachable: true}, f)
	viewer, _, err := dialViewer(t, server, "cb-1")
	if err != nil {
		t.Fatal(err)
	}
	dialog := waitDialog(t, viewer)
	stale := "00000000000000000000000000000000"
	if stale == dialog.ID {
		stale = "11111111111111111111111111111111"
	}
	if err := viewer.WriteJSON(InputMessage{Type: InputTypeDialogDecision, DialogID: stale, Decision: "accept"}); err != nil {
		t.Fatal(err)
	}
	if result := waitDialogResult(t, viewer); result.OK || result.Error != "no_pending_dialog" {
		t.Fatalf("stale answer result: %+v", result)
	}
	f.mu.Lock()
	count := len(f.dialogCommands)
	f.mu.Unlock()
	if count != 0 {
		t.Fatalf("stale answer reached browser: %d commands", count)
	}
	viewer.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		commands := append([]map[string]any(nil), f.dialogCommands...)
		f.mu.Unlock()
		if len(commands) > 0 {
			if commands[0]["accept"] != false {
				t.Fatalf("disconnect did not dismiss: %+v", commands)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("disconnect left browser dialog open")
}

func TestDialogDecisionCannotCrossTargetSwitch(t *testing.T) {
	a := newFakeChrome()
	defer a.close()
	a.startEventMethod = "Page.javascriptDialogOpening"
	a.startEventParams = map[string]any{"type": "confirm", "message": "Old page"}
	b := newFakeChrome()
	defer b.close()
	sess := &fakeTargetSession{
		fakeSession: &fakeSession{port: 9222, attachable: true, humanControl: true},
		pages:       map[string]*fakeChrome{"a": a, "b": b},
	}
	sess.set("a", "a", "b")
	server := newHarness(t, sess, a)
	viewer, _, err := dialViewer(t, server, "cb-1")
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	readTargets(t, viewer, "a")
	dialog := waitDialog(t, viewer)
	if err := viewer.WriteJSON(InputMessage{Type: InputTypeTargetSwitch, Target: "b"}); err != nil {
		t.Fatal(err)
	}
	readTargets(t, viewer, "b")
	waitConns(t, b, 1)
	if err := viewer.WriteJSON(InputMessage{Type: InputTypeDialogDecision, DialogID: dialog.ID, Decision: "accept"}); err != nil {
		t.Fatal(err)
	}
	if result := waitDialogResult(t, viewer); result.OK || (result.Error != "no_pending_dialog" && result.Error != "page_unavailable") {
		t.Fatalf("old target answer: %+v", result)
	}
	b.mu.Lock()
	commands := len(b.dialogCommands)
	b.mu.Unlock()
	if commands != 0 {
		t.Fatalf("old target answer reached new page: %d commands", commands)
	}
}

func TestDialogInputValidation(t *testing.T) {
	for _, input := range []string{
		`{"type":"dialog_decision","dialog_id":"bad","decision":"accept"}`,
		`{"type":"dialog_decision","dialog_id":"00000000000000000000000000000000","decision":"allow"}`,
	} {
		if _, ok := parseInputMessage([]byte(input)); ok {
			t.Fatalf("accepted invalid dialog input %s", input)
		}
	}
}
