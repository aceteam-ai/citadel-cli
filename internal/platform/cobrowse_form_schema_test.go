package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestFormSchemaReadAndHandoff(t *testing.T) {
	m, st, fake := startSessionOnFakeCDP(t)
	defer m.StopAll()
	fake.evaluateValue = func(expr string) any {
		if !strings.Contains(expr, "maxFields = 100") {
			t.Fatalf("unexpected page evaluation: %q", expr)
		}
		return map[string]any{"fields": []any{
			map[string]any{"label": "Name", "kind": "text", "required": true, "value": "secret"},
			map[string]any{"label": "Name", "kind": "text"},
			map[string]any{"label": "", "kind": "password"},
		}, "truncated": false}
	}
	got, err := m.FormSchema(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	calls := fake.callsFor("Runtime.evaluate")
	foundIsolatedRead := false
	for _, call := range calls {
		if expr, _ := call.Params["expression"].(string); strings.Contains(expr, "maxFields = 100") {
			foundIsolatedRead = call.Params["contextId"] == float64(7)
		}
	}
	if !foundIsolatedRead {
		t.Fatalf("form schema was not read in the isolated world: %+v", calls)
	}
	if len(got.Fields) != 3 || !got.Fields[0].Required || !got.Fields[0].Ambiguous || !got.Fields[1].Ambiguous || !got.Fields[2].Ambiguous {
		t.Fatalf("invalid schema: %+v", got)
	}
	encoded, _ := json.Marshal(got)
	if strings.Contains(string(encoded), "secret") {
		t.Fatalf("schema disclosed field value: %s", encoded)
	}
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.FormSchema(st.ID); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("handoff was ignored: %v", err)
	}
}

func TestDecodeFormSchemaBounds(t *testing.T) {
	fields := make([]any, 105)
	for i := range fields {
		fields[i] = map[string]any{"label": strings.Repeat("x", 200), "kind": "text"}
	}
	got, err := decodeFormSchema(map[string]any{"fields": fields})
	if err != nil || len(got.Fields) != 100 || !got.Truncated || len(got.Fields[0].Label) != 160 {
		t.Fatalf("unbounded schema: %+v, %v", got, err)
	}
	if _, err := decodeFormSchema(map[string]any{"fields": "bad"}); err == nil {
		t.Fatal("malformed schema accepted")
	}
	got, err = decodeFormSchema(map[string]any{"fields": []any{map[string]any{"label": strings.Repeat("a", 159) + "é", "kind": "text"}}})
	if err != nil || len(got.Fields) != 1 || !utf8.ValidString(got.Fields[0].Label) || got.Fields[0].Label != strings.Repeat("a", 159) {
		t.Fatalf("label was cut inside a rune: %+v, %v", got, err)
	}
}

func TestCobrowseRealBrowserFormSchema(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("native browser fixture runs in browser CI")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/frame" {
			fmt.Fprint(w, `<label for="other">Name</label><input id="other" value="FRAME-SECRET">`)
			return
		}
		fmt.Fprint(w, `<label for="name">Name</label><input id="name" required value="TOP-SECRET"><iframe src="/frame"></iframe><div id="host"></div><label>Notes <textarea>TEXTAREA-SECRET</textarea></label><div id="question">Question <span contenteditable>EDITABLE-SECRET</span></div><input aria-labelledby="question" value="ARIA-SECRET"><div id="deep"></div><input aria-label="After deep"><script>const root=document.querySelector('#host').attachShadow({mode:'open'});root.innerHTML='<input aria-label="Shadow field" value="SHADOW-SECRET">';let deep=document.querySelector('#deep');for(let i=0;i<10;i++){const child=document.createElement('div');deep.attachShadow({mode:'open'}).appendChild(child);deep=child;}deep.innerHTML='<input aria-label="Too deep">';</script>`)
	}))
	defer page.Close()
	m := NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(LaunchOptions{Quiet: true})
	defer m.StopAll()
	st, err := m.StartSession(page.URL)
	if err != nil {
		t.Fatal(err)
	}
	var got FormSchemaResult
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("last form schema: %+v, error: %v", got, err)
		}
	})
	waitCond(t, 30*time.Second, "form schema", func() bool {
		got, err = m.FormSchema(st.ID)
		return err == nil && len(got.Fields) == 6
	})
	if !got.Fields[0].Required || !got.Fields[0].Ambiguous || !got.Fields[1].Ambiguous {
		t.Fatalf("missing required or ambiguity markers: %+v", got)
	}
	foundShadow, foundFrame, foundNotes, foundQuestion, foundAfterDeep := false, false, false, false, false
	for _, field := range got.Fields {
		foundShadow = foundShadow || field.Label == "Shadow field"
		foundFrame = foundFrame || field.Frame != ""
		foundNotes = foundNotes || field.Label == "Notes"
		foundQuestion = foundQuestion || field.Label == "Question"
		foundAfterDeep = foundAfterDeep || field.Label == "After deep"
	}
	encoded, _ := json.Marshal(got)
	if !foundShadow || !foundFrame || !foundNotes || !foundQuestion || !foundAfterDeep || !got.Truncated || strings.Contains(string(encoded), "SECRET") {
		t.Fatalf("nested discovery or value omission failed: %s", encoded)
	}
}
