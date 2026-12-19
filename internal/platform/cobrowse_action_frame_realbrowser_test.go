package platform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCobrowseRealBrowserModalFrameActions(t *testing.T) {
	if os.Getenv("CITADEL_COBROWSE_BROWSER_IT") == "" && os.Getenv("CITADEL_REAL_BROWSER_TESTS") == "" {
		t.Skip("native browser fixture runs in browser CI")
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/frame" {
			fmt.Fprint(w, `<input id="answer" oninput="document.querySelector('#typed').textContent=this.value"><output id="typed"></output><select id="choice" onchange="document.querySelector('#selected').textContent=this.value"><option value="a">A</option><option value="b">B</option></select><output id="selected"></output><button id="go" onclick="document.querySelector('#state').textContent='clicked'">Next</button><output id="state">waiting</output>`)
			return
		}
		fmt.Fprint(w, `<output id="state">outside</output><dialog open><iframe name="questions" src="/frame" style="width:400px;height:250px"></iframe></dialog>`)
	}))
	defer page.Close()
	m := NewCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	m.SetLaunchOptions(LaunchOptions{Quiet: true})
	defer m.StopAll()
	st, err := m.StartSession(page.URL)
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 30*time.Second, "modal iframe", func() bool {
		got, _, err := m.ExtractTargetFrameBounded(st.ID, "", "questions", "#state", nil, 30)
		return err == nil && got.Text == "waiting"
	})
	if _, err := m.ClickFrame(st.ID, "missing-frame", "#go"); err == nil {
		t.Fatal("missing frame was clicked")
	}
	if _, err := m.TypeWith(st.ID, "x", TypeOptions{Frame: "missing-frame", Selector: "#answer"}); err == nil {
		t.Fatal("missing frame was typed into")
	}
	if _, err := m.SelectFrame(st.ID, "missing-frame", "#choice", "b", ""); err == nil {
		t.Fatal("missing frame was selected")
	}
	if _, err := m.ClickFrame(st.ID, "dialog[open] iframe", "#go"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.TypeWith(st.ID, "hello", TypeOptions{Frame: "questions", Selector: "#answer", Clear: true}); err != nil {
		t.Fatal(err)
	}
	if got, err := m.SelectFrame(st.ID, "0", "#choice", "b", ""); err != nil || got.Value != "b" {
		t.Fatalf("frame select: %+v, %v", got, err)
	}
	for selector, want := range map[string]string{"#state": "clicked", "#typed": "hello", "#selected": "b"} {
		got, _, err := m.ExtractTargetFrameBounded(st.ID, "", "questions", selector, nil, 30)
		if err != nil || got.Text != want {
			t.Fatalf("%s: %+v, %v", selector, got, err)
		}
	}
	outer, err := m.ExtractBounded(st.ID, "#state", nil, 30)
	if err != nil || outer.Text != "outside" {
		t.Fatalf("top document was changed: %+v, %v", outer, err)
	}
	s, err := m.sessionForAction(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.pinAction()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeEvaluate(p, `(()=>{let e=document.createElement('div');e.style='position:fixed;inset:0;z-index:2147483647;background:white';document.body.append(e);return true})()`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ClickFrame(st.ID, "questions", "#go"); err == nil {
		t.Fatal("iframe click passed through a covering element")
	}
}
