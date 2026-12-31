package cobrowsetask

import (
	"strings"
	"testing"
)

func TestDecodeActionReadOnlyContract(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"navigate", `{"action":"navigate","url":"https://example.test/profile"}`, "navigate"},
		{"read", `{"action":"read"}`, "read"},
		{"extract", `{"action":"extract","selector":"main"}`, "extract"},
		{"scroll down", `{"action":"scroll","dy":600}`, "scroll"},
		{"scroll up", `{"action":"scroll","dy":-250.5}`, "scroll"},
		{"done", `{"action":"done","result":{"name":"Ada"}}`, "done"},
		{"stuck", `{"action":"stuck","reason":"login required"}`, "stuck"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action, err := DecodeAction([]byte(tc.raw))
			if err != nil || action.Kind != tc.want {
				t.Fatalf("action = %+v, %v", action, err)
			}
		})
	}
}

func TestDecodeActionRefusesWritesAndAmbiguousOutput(t *testing.T) {
	for _, raw := range []string{
		`{"action":"click","selector":"a"}`,
		`{"action":"type","selector":"input","text":"secret"}`,
		`{"action":"submit"}`,
		`{"action":"scroll"}`,
		`{"action":"scroll","dy":0}`,
		`{"action":"scroll","dy":10001}`,
		`{"action":"scroll","dy":-10001}`,
		`{"action":"scroll","dy":"100"}`,
		`{"action":"scroll","dy":100,"selector":"main"}`,
		`{"action":"scroll","dy":100,"url":"https://example.test"}`,
		`{"action":"read","dy":100}`,
		`{"action":"extract","selector":"main","dy":100}`,
		`{"action":"navigate","url":"file:///etc/passwd"}`,
		`{"action":"navigate","url":"https://user:pass@example.test"}`,
		`{"action":"navigate","url":"/relative"}`,
		`{"action":"navigate","url":"https://example.test","selector":"form"}`,
		`{"action":"read","url":"https://example.test"}`,
		`{"action":"done"}`,
		`{"action":"done","result":null,"url":"https://example.test"}`,
		`{"action":"stuck","reason":" "}`,
		`{"action":"read"} {"action":"navigate","url":"https://example.test"}`,
		`{"action":"read","extra":true}`,
		strings.Repeat("x", MaxActionBytes+1),
	} {
		if action, err := DecodeAction([]byte(raw)); err == nil {
			t.Fatalf("accepted unsafe model output %q as %+v", raw, action)
		}
	}
}

func TestResultSchemaValidatesBoundedJSONWithoutExternalFetch(t *testing.T) {
	schema, err := CompileResultSchema([]byte(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":false}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate([]byte(`{"name":"Ada"}`)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"name":3}`,
		`{"name":"Ada","extra":true}`,
		`{"name":"Ada"}{"name":"Grace"}`,
		strings.Repeat("x", MaxResultBytes+1),
	} {
		if err := schema.Validate([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid result %q", raw)
		}
	}
	for _, raw := range []string{
		`null`, `[]`, `{"$ref":"https://example.test/schema.json"}`,
		strings.Repeat("x", MaxSchemaBytes+1),
	} {
		if _, err := CompileResultSchema([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid schema %q", raw)
		}
	}
}
