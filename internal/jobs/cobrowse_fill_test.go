package jobs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestParseFillActionBuildsFields(t *testing.T) {
	id, fields, opts, err := parseFillAction(map[string]string{
		"session_id": "s1", "stop_on_error": "false", "frame": "#f",
		"fields": `[{"selector":"#a","value":"x"},{"selector":"#b","value":"","clear":true},{"selector":"#c","value":"y","clear":false},
			{"selector":"#d","option":""},{"selector":"#e","option_label":"Canada"},{"selector":"#g","checked":false}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "s1" || opts.StopOnError || opts.Frame != "#f" || len(fields) != 6 {
		t.Fatalf("id=%q opts=%+v n=%d", id, opts, len(fields))
	}
	want := []platform.FillField{
		{Kind: platform.FillText, Selector: "#a", Value: "x", Clear: true},
		{Kind: platform.FillText, Selector: "#b", Clear: true},
		{Kind: platform.FillText, Selector: "#c", Value: "y"},
		{Kind: platform.FillSelect, Selector: "#d"},
		{Kind: platform.FillSelect, Selector: "#e", Value: "Canada", ByLabel: true},
		{Kind: platform.FillCheckbox, Selector: "#g"},
	}
	for i := range want {
		if fields[i] != want[i] {
			t.Fatalf("field %d = %#v", i, fields[i].Kind)
		}
	}
	if _, _, opts, _ := parseFillAction(map[string]string{"session_id": "s1", "fields": `[{"selector":"#a","checked":true}]`}); !opts.StopOnError {
		t.Fatal("stop_on_error must default to true")
	}
}

func TestParseFillActionRefusalsNameNoValue(t *testing.T) {
	const secret = "SYNTHETIC-PARSE-SECRET-2554"
	many := "[" + strings.Repeat(`{"selector":"#a","checked":true},`, platform.MaxCobrowseFillFields) + `{"selector":"#a","checked":true}]`
	cases := map[string]map[string]string{
		"no session":      {"fields": `[{"selector":"#a","value":"` + secret + `"}]`},
		"bad stop":        {"session_id": "s", "stop_on_error": "yes", "fields": `[]`},
		"not json":        {"session_id": "s", "fields": secret},
		"empty":           {"session_id": "s", "fields": `[]`},
		"too many":        {"session_id": "s", "fields": many},
		"null item":       {"session_id": "s", "fields": `[null]`},
		"unknown key":     {"session_id": "s", "fields": `[{"selector":"#a","value":"` + secret + `","` + secret + `":1}]`},
		"alternate case":  {"session_id": "s", "fields": `[{"selector":"#a","Value":"` + secret + `"}]`},
		"two kinds":       {"session_id": "s", "fields": `[{"selector":"#a","value":"` + secret + `","checked":true}]`},
		"no kind":         {"session_id": "s", "fields": `[{"selector":"#a"}]`},
		"clear on select": {"session_id": "s", "fields": `[{"selector":"#a","option":"` + secret + `","clear":true}]`},
		"value not str":   {"session_id": "s", "fields": `[{"selector":"#a","value":5}]`},
		"null value":      {"session_id": "s", "fields": `[{"selector":"#a","value":null}]`},
		"checked str":     {"session_id": "s", "fields": `[{"selector":"#a","checked":"` + secret + `"}]`},
		"empty selector":  {"session_id": "s", "fields": `[{"selector":"","value":"` + secret + `"}]`},
		"empty no clear":  {"session_id": "s", "fields": `[{"selector":"#a","value":"","clear":false}]`},
		"too long":        {"session_id": "s", "fields": `[{"selector":"#a","value":"` + strings.Repeat("x", platform.MaxCobrowseFillTextRunes+1) + `"}]`},
	}
	for name, payload := range cases {
		_, _, _, err := parseFillAction(payload)
		var fe *platform.FillFieldError
		if !errors.As(err, &fe) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("%s: refusal echoes the value: %v", name, err)
		}
	}
}

func TestFillBudgetFollowsTimeoutMS(t *testing.T) {
	if got := fillBudget(JobContext{}, map[string]string{}); got != 0 {
		t.Fatalf("no timeout_ms: %v", got)
	}
	if got := fillBudget(JobContext{}, map[string]string{"timeout_ms": "nonsense"}); got != 0 {
		t.Fatalf("bad timeout_ms: %v", got)
	}
	if got := fillBudget(JobContext{}, map[string]string{"timeout_ms": "60000"}); got != 59*time.Second {
		t.Fatalf("timeout_ms 60000: %v", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if got := fillBudget(JobContext{Ctx: ctx}, map[string]string{"timeout_ms": "60000"}); got > 9*time.Second || got < 8*time.Second {
		t.Fatalf("job deadline must bound the budget: %v", got)
	}
	if got := fillBudget(JobContext{}, map[string]string{"timeout_ms": "500"}); got <= 0 || got > time.Millisecond {
		t.Fatalf("tiny timeout_ms: %v", got)
	}
	// fmt.Sprint renders a large JSON number in exponent form.
	if got := fillBudget(JobContext{}, map[string]string{"timeout_ms": "1e+06"}); got != platform.MaxCobrowseFillBudget-time.Second {
		t.Fatalf("exponent timeout_ms: %v", got)
	}
	if got := fillBudget(JobContext{}, map[string]string{"timeout_ms": "45000.5"}); got < 44*time.Second || got > 45*time.Second {
		t.Fatalf("fractional timeout_ms: %v", got)
	}
	for _, bad := range []string{"-5", "0", "NaN", "+Inf"} {
		if got := fillBudget(JobContext{}, map[string]string{"timeout_ms": bad}); got != 0 {
			t.Fatalf("timeout_ms %q: %v", bad, got)
		}
	}
}

func TestCapabilitiesAdvertiseBatchFillNotIdempotency(t *testing.T) {
	out, err := runSession(t, map[string]string{"action": "capabilities"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), platform.BatchFillV1) || strings.Contains(string(out), "idempotency") {
		t.Fatalf("capabilities = %s", out)
	}
}
