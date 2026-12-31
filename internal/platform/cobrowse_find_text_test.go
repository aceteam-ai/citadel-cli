package platform

import (
	"errors"
	"strings"
	"testing"
)

func TestFindTextPassesQueryAsData(t *testing.T) {
	m, st, fake := startSessionOnFakeCDP(t)
	defer m.StopAll()
	if st.FindText != FindTextV1 {
		t.Fatalf("status does not advertise find_text: %+v", st)
	}
	var sent string
	fake.evaluateValue = func(expr string) any {
		if strings.Contains(expr, "perceivable") {
			sent = expr
		}
		return snapshotValue([]any{}...)
	}
	got, err := m.FindText(st.ID, " a\"}); alert(1)//\u200B  b ", true)
	if err != nil || got.Matches == nil || len(got.Matches) != 0 {
		t.Fatalf("no match = %+v, %v", got, err)
	}
	if !strings.HasSuffix(sent, `({"chars":32768,"exact":true,"find":"a\"}); alert(1)// b","nodes":20})`) {
		t.Fatalf("query not encoded as data: %q", sent[max(0, len(sent)-120):])
	}
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.FindText(st.ID, "a", false); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("handoff was ignored: %v", err)
	}
}

func TestFindTextRefusesBadQueryWithoutEchoingIt(t *testing.T) {
	m := newCobrowseSessionManager(t.TempDir(), 1)
	for _, text := range []string{"", " \t", "\u200B\u202E", strings.Repeat("q", MaxFindTextRunes+1)} {
		_, err := m.FindText("missing", text, false)
		if err == nil || !strings.Contains(err.Error(), "requires 'text'") || strings.Contains(err.Error(), "qq") {
			t.Errorf("%.10q: %v", text, err)
		}
	}
}
