package browsersteps

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func doc(steps ...string) json.RawMessage {
	return json.RawMessage(`{"version":1,"profile":"throwaway","steps":[` + strings.Join(steps, ",") + `]}`)
}

const gotoStep = `{"action":"goto","url":"https://app.aceteam.ai/login","timeout_ms":10000}`

func TestParseAcceptsEveryAction(t *testing.T) {
	raw := doc(gotoStep,
		`{"action":"click","selector":"#start","timeout_ms":5000}`,
		`{"action":"type","selector":"input[name=q]","text":"hello\nworld","timeout_ms":5000}`,
		`{"action":"select","selector":"select#plan","value":"pro","timeout_ms":5000}`,
		`{"action":"check","selector":"#agree","checked":true,"timeout_ms":5000}`,
		`{"action":"wait_for","selector":".done","timeout_ms":30000}`,
		`{"action":"extract","selector":"h1","name":"title","timeout_ms":5000}`,
		`{"action":"screenshot","name":"after-submit","timeout_ms":5000}`,
		`{"action":"assert_text","selector":".status","text":"Saved","timeout_ms":5000}`,
	)
	plan, err := Parse(raw, V1Allowlist())
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if plan.Profile != ProfileThrowaway || len(plan.Steps) != 9 {
		t.Fatalf("plan = %+v", plan)
	}
	want := []Step{
		{Action: ActionGoto, TimeoutMS: 10000, URL: "https://app.aceteam.ai/login"},
		{Action: ActionClick, TimeoutMS: 5000, Selector: "#start"},
		{Action: ActionType, TimeoutMS: 5000, Selector: "input[name=q]", Text: "hello\nworld"},
		{Action: ActionSelect, TimeoutMS: 5000, Selector: "select#plan", Value: "pro"},
		{Action: ActionCheck, TimeoutMS: 5000, Selector: "#agree", Checked: true},
		{Action: ActionWaitFor, TimeoutMS: 30000, Selector: ".done"},
		{Action: ActionExtract, TimeoutMS: 5000, Selector: "h1", Name: "title"},
		{Action: ActionScreenshot, TimeoutMS: 5000, Name: "after-submit"},
		{Action: ActionAssertText, TimeoutMS: 5000, Selector: ".status", Text: "Saved"},
	}
	for i := range want {
		if plan.Steps[i] != want[i] {
			t.Errorf("step %d = %+v, want %+v", i, plan.Steps[i], want[i])
		}
	}
}

func TestParseRefuses(t *testing.T) {
	long := strings.Repeat("a", MaxSelectorLen+1)
	many := make([]string, MaxSteps+1)
	for i := range many {
		many[i] = gotoStep
	}
	shots := []string{gotoStep}
	for i := 0; i <= MaxScreenshots; i++ {
		shots = append(shots, fmt.Sprintf(`{"action":"screenshot","name":"s%d","timeout_ms":100}`, i))
	}
	slow := []string{}
	for i := 0; i < 11; i++ {
		slow = append(slow, `{"action":"goto","url":"https://aceteam.ai/","timeout_ms":60000}`)
	}
	cases := map[string]json.RawMessage{
		"not an object":       json.RawMessage(`[]`),
		"trailing json":       json.RawMessage(`{"version":1,"profile":"throwaway","steps":[` + gotoStep + `]} {}`),
		"duplicate key":       json.RawMessage(`{"version":1,"version":1,"profile":"throwaway","steps":[` + gotoStep + `]}`),
		"wrong version":       json.RawMessage(`{"version":2,"profile":"throwaway","steps":[` + gotoStep + `]}`),
		"float version":       json.RawMessage(`{"version":1.0,"profile":"throwaway","steps":[` + gotoStep + `]}`),
		"persistent profile":  json.RawMessage(`{"version":1,"profile":"persistent","steps":[` + gotoStep + `]}`),
		"extra top key":       json.RawMessage(`{"version":1,"profile":"throwaway","steps":[` + gotoStep + `],"script":"x"}`),
		"missing steps":       json.RawMessage(`{"version":1,"profile":"throwaway"}`),
		"empty steps":         doc(),
		"too many steps":      doc(many...),
		"first not goto":      doc(`{"action":"click","selector":"a","timeout_ms":1000}`),
		"unknown action":      doc(gotoStep, `{"action":"evaluate","selector":"a","timeout_ms":1000}`),
		"case alias action":   doc(gotoStep, `{"action":"Click","selector":"a","timeout_ms":1000}`),
		"script key":          doc(gotoStep, `{"action":"click","selector":"a","script":"alert(1)","timeout_ms":1000}`),
		"case alias key":      doc(gotoStep, `{"action":"click","Selector":"a","timeout_ms":1000}`),
		"missing timeout":     doc(gotoStep, `{"action":"click","selector":"a"}`),
		"timeout too short":   doc(gotoStep, `{"action":"click","selector":"a","timeout_ms":99}`),
		"timeout too long":    doc(gotoStep, `{"action":"click","selector":"a","timeout_ms":60001}`),
		"timeout string":      doc(gotoStep, `{"action":"click","selector":"a","timeout_ms":"1000"}`),
		"timeout exponent":    doc(gotoStep, `{"action":"click","selector":"a","timeout_ms":1e3}`),
		"total timeout":       doc(slow...),
		"empty selector":      doc(gotoStep, `{"action":"click","selector":"","timeout_ms":1000}`),
		"long selector":       doc(gotoStep, `{"action":"click","selector":"`+long+`","timeout_ms":1000}`),
		"newline selector":    doc(gotoStep, `{"action":"click","selector":"a\nb","timeout_ms":1000}`),
		"empty text":          doc(gotoStep, `{"action":"type","selector":"a","text":"","timeout_ms":1000}`),
		"control in text":     doc(gotoStep, `{"action":"type","selector":"a","text":"a\u0007","timeout_ms":1000}`),
		"password field":      doc(gotoStep, `{"action":"type","selector":"input[type=password]","text":"x","timeout_ms":1000}`),
		"token field":         doc(gotoStep, `{"action":"type","selector":"#API-Token","text":"x","timeout_ms":1000}`),
		"checked not bool":    doc(gotoStep, `{"action":"check","selector":"a","checked":"true","timeout_ms":1000}`),
		"bad name":            doc(gotoStep, `{"action":"extract","selector":"h1","name":"../x","timeout_ms":1000}`),
		"upper name":          doc(gotoStep, `{"action":"screenshot","name":"Shot","timeout_ms":1000}`),
		"duplicate name":      doc(gotoStep, `{"action":"extract","selector":"h1","name":"a","timeout_ms":1000}`, `{"action":"screenshot","name":"a","timeout_ms":1000}`),
		"too many shots":      doc(shots...),
		"off allowlist":       doc(`{"action":"goto","url":"https://example.com/","timeout_ms":1000}`),
		"http":                doc(`{"action":"goto","url":"http://aceteam.ai/","timeout_ms":1000}`),
		"lookalike host":      doc(`{"action":"goto","url":"https://evilaceteam.ai/","timeout_ms":1000}`),
		"later goto off list": doc(gotoStep, `{"action":"goto","url":"https://aceteam.ai.example.com/","timeout_ms":1000}`),
	}
	for name, raw := range cases {
		if _, err := Parse(raw, V1Allowlist()); err == nil {
			t.Errorf("%s: Parse accepted %s", name, raw)
		}
	}
}

func TestParseCannotWidenAllowlist(t *testing.T) {
	raw := json.RawMessage(`{"version":1,"profile":"throwaway","allow":["example.com"],"steps":[{"action":"goto","url":"https://example.com/","timeout_ms":1000}]}`)
	if _, err := Parse(raw, V1Allowlist()); err == nil {
		t.Fatal("a step list widened the allowlist")
	}
}
