package platform

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestNativeDialogKindIsClosedSet(t *testing.T) {
	cases := []struct {
		params any
		want   string
	}{
		{map[string]any{"type": "confirm"}, "confirm"},
		{map[string]any{"type": "beforeunload"}, "beforeunload"},
		{map[string]any{"type": "custom text"}, "other"},
		{map[string]any{"type": 3.0}, "other"},
		{map[string]any{}, "other"},
		{nil, "other"},
	}
	for _, c := range cases {
		if got := nativeDialogKind(c.params); got != c.want {
			t.Errorf("nativeDialogKind(%v) = %q, want %q", c.params, got, c.want)
		}
	}
}

func TestNativeDialogReportNamesKindWithoutMessage(t *testing.T) {
	for _, kind := range []string{"alert", "confirm", "prompt"} {
		t.Run(kind, func(t *testing.T) {
			f := startLatencyCDP(t, func(f *latencyCDP) {
				f.dialogOn = "Input.insertText"
				f.dialogType = kind
				f.focus = "textarea"
			})
			m, id := newBudgetSession(t, f)
			st, err := m.Type(id, "sample")
			ae, ok := AsActionIncomplete(err)
			if !ok {
				t.Fatalf("want incomplete action, got %v", err)
			}
			if ae.Effects.Dialog != kind || !ae.Effects.DialogDismissed {
				t.Fatalf("effects dialog=%q dismissed=%v, want dismissed %q", ae.Effects.Dialog, ae.Effects.DialogDismissed, kind)
			}
			if st.Effects == nil || st.Effects.Dialog != kind || !st.Effects.DialogDismissed {
				t.Fatalf("status effects %+v do not name the dismissed dialog", st.Effects)
			}
			var de *NativeDialogError
			if !errors.As(err, &de) || de.Type != kind || !de.Dismissed {
				t.Fatalf("cause %v does not report the dismissed %s dialog", err, kind)
			}
			if !strings.Contains(err.Error(), kind+" dialog, dismissed by the node") {
				t.Fatalf("error text does not name the dialog: %v", err)
			}
			raw, merr := json.Marshal(st)
			if merr != nil {
				t.Fatal(merr)
			}
			if !strings.Contains(string(raw), `"dialog":"`+kind+`"`) {
				t.Fatalf("status json lacks the dialog kind: %s", raw)
			}
			for _, s := range []string{err.Error(), string(raw)} {
				if strings.Contains(s, "hidden page content") {
					t.Fatalf("dialog message leaked: %s", s)
				}
			}
		})
	}
}

func TestNativeDialogReportLeftForViewer(t *testing.T) {
	f := startLatencyCDP(t, func(f *latencyCDP) {
		f.dialogOn = "Input.insertText"
		f.dialogType = "confirm"
		f.dialogViewerDecision = true
		f.focus = "textarea"
	})
	m, id := newBudgetSession(t, f)
	if !m.MarkAttached(id) {
		t.Fatal("could not attach viewer")
	}
	_, err := m.Type(id, "sample")
	var de *NativeDialogError
	if !errors.As(err, &de) || de.Type != "confirm" || de.Dismissed {
		t.Fatalf("want confirm dialog left for the viewer, got %v", err)
	}
	if ae, ok := AsActionIncomplete(err); ok && (ae.Effects.Dialog != "confirm" || ae.Effects.DialogDismissed) {
		t.Fatalf("effects %+v", ae.Effects)
	}
}

func TestNativeDialogBeforeUnloadReportedOnNavigate(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	f.mu.Lock()
	f.dialogOn = "Page.navigate"
	f.dialogType = "beforeunload"
	f.mu.Unlock()
	_, err := m.Navigate(id, "http://example.test/next")
	var de *NativeDialogError
	if !errors.As(err, &de) || de.Type != "beforeunload" || !de.Dismissed {
		t.Fatalf("want dismissed beforeunload report, got %v", err)
	}
}

func TestNativeDialogBeforeActionReportsKind(t *testing.T) {
	f := startLatencyCDP(t, nil)
	m, id := newBudgetSession(t, f)
	f.mu.Lock()
	f.dialogOn = "Runtime.evaluate"
	f.dialogType = "prompt"
	f.mu.Unlock()
	x, y := 4.0, 5.0
	_, err := m.Click(id, "", &x, &y)
	var de *NativeDialogError
	if !errors.As(err, &de) || de.Type != "prompt" || !de.Dismissed {
		t.Fatalf("want dismissed prompt report, got %v", err)
	}
}
