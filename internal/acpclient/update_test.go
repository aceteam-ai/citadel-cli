package acpclient

import (
	"encoding/json"
	"strings"
	"testing"
)

func upd(t *testing.T, body string) Update {
	t.Helper()
	u, err := ParseUpdate(json.RawMessage(body))
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return u
}

func TestParseUpdateKnownKinds(t *testing.T) {
	m := upd(t, `{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}`)
	if m.Kind != KindMessage || m.Text != "hi" || m.SessionID != "s" {
		t.Fatalf("%+v", m)
	}
	if th := upd(t, `{"sessionId":"s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"hm"}}}`); th.Kind != KindThought || th.Text != "hm" {
		t.Fatalf("%+v", th)
	}
	tc := upd(t, `{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Read file","kind":"read","status":"pending"}}`)
	if tc.Kind != KindToolCall || tc.ToolCallID != "t1" || tc.ToolKind != "read" || tc.Status != "pending" || tc.Title != "Read file" {
		t.Fatalf("%+v", tc)
	}
	if td := upd(t, `{"sessionId":"s","update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed"}}`); td.Kind != KindToolDone || td.Status != "completed" {
		t.Fatalf("%+v", td)
	}
	if p := upd(t, `{"sessionId":"s","update":{"sessionUpdate":"plan","entries":[{},{}]}}`); p.Kind != KindPlan || p.PlanEntries != 2 {
		t.Fatalf("%+v", p)
	}
}

// An update kind this client has never heard of is an "other" event, not an
// error, and its discriminator is only ever carried sanitized and short.
func TestParseUpdateUnknownKindIsOther(t *testing.T) {
	u := upd(t, `{"sessionId":"s","update":{"sessionUpdate":"brand_new_kind","whatever":1}}`)
	if u.Kind != KindOther || u.RawKind != "brand_new_kind" {
		t.Fatalf("%+v", u)
	}
	u = upd(t, `{"sessionId":"s","update":{"sessionUpdate":"\u001b[31mred`+strings.Repeat("z", 500)+`"}}`)
	if u.Kind != KindOther || len(u.RawKind) > 64 || strings.ContainsRune(u.RawKind, 0x1b) {
		t.Fatalf("raw kind %q", u.RawKind)
	}
}

func TestParseUpdateRefusesShapelessParamsAndBoundsText(t *testing.T) {
	for _, b := range []string{`[]`, `"x"`, `{"sessionId":"s"}`, `{"sessionId":"s","update":{}}`} {
		if _, err := ParseUpdate(json.RawMessage(b)); err == nil {
			t.Errorf("%s was accepted", b)
		}
	}
	big := strings.Repeat("é", MaxTextBytes) // two bytes each
	u := upd(t, `{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"`+big+`"}}}`)
	if len(u.Text) > MaxTextBytes || !strings.HasSuffix(u.Text, "é") {
		t.Fatalf("text %d bytes", len(u.Text))
	}
	if img := upd(t, `{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"image","text":"x"}}}`); img.Text != "" {
		t.Fatalf("non-text content leaked text: %+v", img)
	}
}

func TestParsePermissionRequestBoundsAndRefuses(t *testing.T) {
	r, err := ParsePermissionRequest(json.RawMessage(`{"sessionId":"s","toolCall":{"toolCallId":"t","title":"Run","kind":"execute"},"options":[
	 {"optionId":"a","name":"Allow","kind":"allow_once"},{"optionId":"","kind":"allow_once"},{"optionId":"r","kind":"reject_once"}]}`))
	if err != nil || r.ToolCall.Kind != "execute" || len(r.Options) != 2 || r.Options[1].OptionID != "r" {
		t.Fatalf("%+v %v", r, err)
	}
	for _, b := range []string{`{}`, `{"sessionId":"s"}`, `[]`} {
		if _, err := ParsePermissionRequest(json.RawMessage(b)); err == nil {
			t.Errorf("%s was accepted", b)
		}
	}
	many := strings.Repeat(`{"optionId":"o","kind":"allow_once"},`, 40)
	r, _ = ParsePermissionRequest(json.RawMessage(`{"sessionId":"s","toolCall":{"toolCallId":"t"},"options":[` + many + `{"optionId":"z","kind":"reject_once"}]}`))
	if len(r.Options) != maxPermissionOptions {
		t.Fatalf("options not bounded: %d", len(r.Options))
	}
}

func TestPermissionResponseShapes(t *testing.T) {
	b, _ := json.Marshal(Selected("a"))
	if string(b) != `{"outcome":{"outcome":"selected","optionId":"a"}}` {
		t.Fatal(string(b))
	}
	b, _ = json.Marshal(Cancelled())
	if string(b) != `{"outcome":{"outcome":"cancelled"}}` {
		t.Fatal(string(b))
	}
}
