package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

const captureSentinel = "SENTINEL-credential-9f3a"

func observeJSON(c *networkCapture, session, method, params string) {
	c.observe(session, method, json.RawMessage(params))
}

func TestRedactCapturedURL(t *testing.T) {
	const s = captureSentinel
	for raw, want := range map[string]string{
		"https://a.test/p?page=2&sort=asc":            "https://a.test/p?page=2&sort=asc",
		"https://a.test/p?access_token=" + s + "&q=1": "https://a.test/p?access_token=REDACTED&q=1",
		"https://a.test/p?API_KEY=" + s:               "https://a.test/p?API_KEY=REDACTED",
		"https://a.test/p?client_secret=" + s:         "https://a.test/p?client_secret=REDACTED",
		"https://a.test/p?X-Amz-Signature=" + s:       "https://a.test/p?X-Amz-Signature=REDACTED",
		"https://a.test/p?oauth_verifier=" + s:        "https://a.test/p?oauth_verifier=REDACTED",
		"https://a.test/p?sessionid=" + s:             "https://a.test/p?sessionid=REDACTED",
		"https://a.test/p?code=" + s + "&state=x":     "https://a.test/p?code=REDACTED&state=x",
		"https://a.test/p?password=" + s:              "https://a.test/p?password=REDACTED",
		"https://a.test/p?sig=" + s:                   "https://a.test/p?sig=REDACTED",
		// Encoded names, nested and doubly nested values, bare values.
		"https://a.test/p?%74oken=" + s:                             "https://a.test/p?%74oken=REDACTED",
		"https://a.test/p?%2574oken=" + s:                           "https://a.test/p?%2574oken=REDACTED",
		"https://a.test/p?next=https%3A%2F%2Fb.test%3Ftoken%3D" + s: "https://a.test/p?next=REDACTED",
		"https://a.test/p?next=x%253Ftoken%253D" + s:                "https://a.test/p?next=REDACTED",
		"https://a.test/p?d=%7B%22token%22%3A%22" + s + "%22%7D":    "https://a.test/p?d=REDACTED",
		"https://a.test/p?a=%zz" + s:                                "https://a.test/p?a=REDACTED",
		"https://a.test/p?" + s:                                     "https://a.test/p?REDACTED",
		"https://a.test/p;jsessionid=" + s + "/x":                   "https://a.test/p;jsessionid=REDACTED/x",
		// Userinfo, fragment and non-web URLs.
		"https://user:" + s + "@a.test/p#access_token=" + s: "https://a.test/p",
		"data:text/html," + s:                               "data:",
		"blob:https://a.test/" + s:                          "blob:",
		"https://a.test/%zz?t=" + s:                         "",
	} {
		got := redactCapturedURL(raw)
		if got != want {
			t.Errorf("redactCapturedURL(%q) = %q, want %q", raw, got, want)
		}
		if strings.Contains(got, s) {
			t.Errorf("sentinel survived in %q", got)
		}
	}
	if got := redactCapturedURL("https://a.test/?q=" + strings.Repeat("x", 9000)); len(got) != maxCapturedURL {
		t.Errorf("long URL kept %d bytes", len(got))
	}
}

// The credential is in every place a request can carry one. It must not reach
// a read, and must not be in the stored state either.
func TestNetworkCaptureNeverStoresACredential(t *testing.T) {
	c := newNetworkCapture()
	s := captureSentinel
	headers := `{"Authorization":"Bearer ` + s + `","Cookie":"sid=` + s + `","Set-Cookie":"sid=` + s + `"}`
	send := func(id string) string {
		return `{"requestId":"` + id + `","type":"XHR","timestamp":10,"wallTime":1700000000,"documentURL":"https://a.test/?token=` + s + `",
			"request":{"method":"POST","url":"https://u:` + s + `@a.test/x?token=` + s + `#` + s + `","urlFragment":"` + s + `","headers":` + headers + `,"postData":"` + s + `"}`
	}
	observeJSON(c, "p", "Network.requestWillBeSent", send("1")+`}`)
	observeJSON(c, "p", "Network.requestWillBeSentExtraInfo", `{"requestId":"1","headers":`+headers+`}`)
	observeJSON(c, "p", "Network.requestWillBeSent", send("1")+`,"redirectResponse":{"status":302,"headers":`+headers+`}}`)
	observeJSON(c, "p", "Network.responseReceived", `{"requestId":"1","timestamp":10.5,"type":"XHR","response":{"status":200,"url":"`+s+`","headers":`+headers+`,"requestHeaders":`+headers+`}}`)
	observeJSON(c, "p", "Network.responseReceivedExtraInfo", `{"requestId":"1","headers":`+headers+`}`)
	observeJSON(c, "p", "Network.loadingFinished", `{"requestId":"1","timestamp":11,"encodedDataLength":42}`)
	observeJSON(c, "p", "Network.requestWillBeSent", send("2")+`}`)
	observeJSON(c, "p", "Network.loadingFailed", `{"requestId":"2","timestamp":11,"errorText":"`+s+`","blockedReason":"`+s+`"}`)
	observeJSON(c, "p", "Network.requestWillBeSent", `{"requestId":"3","type":"`+s+`","request":{"method":"`+s+`","url":"data:,`+s+`"}}`)

	out, err := json.Marshal(c.read(0, 100))
	if err != nil {
		t.Fatal(err)
	}
	state := string(out) + fmt.Sprintf("%+v", c.entries)
	for id, p := range c.pending {
		state += id + fmt.Sprintf("%+v", *p)
	}
	if strings.Contains(state, s) {
		t.Fatalf("credential stored: %s", state)
	}

	got := c.read(0, 100).Entries
	if len(got) != 3 || got[0].Status != 302 || got[1].Status != 200 || got[1].Size != 42 || got[2].Failure != "failed" {
		t.Fatalf("entries = %+v", got)
	}
	if d := got[1].Timing.DurationMS; d == nil || *d != 1000 {
		t.Fatalf("duration = %v", d)
	}
	if d := got[1].Timing.ResponseMS; d == nil || *d != 500 {
		t.Fatalf("response = %v", d)
	}
}

func recordRequests(c *networkCapture, from, to int) {
	for i := from; i <= to; i++ {
		observeJSON(c, "p", "Network.requestWillBeSent", fmt.Sprintf(`{"requestId":"r%d","timestamp":1,"request":{"method":"GET","url":"https://a.test/%d"}}`, i, i))
		observeJSON(c, "p", "Network.loadingFinished", fmt.Sprintf(`{"requestId":"r%d","timestamp":2}`, i))
	}
}

func TestNetworkCaptureEvictsAndPages(t *testing.T) {
	c := newNetworkCapture()
	recordRequests(c, 1, networkCaptureEntries+7)
	all := c.read(0, 10*networkCaptureEntries)
	if len(all.Entries) != networkCaptureEntries || all.Entries[0].Seq != 8 || all.NextSeq != networkCaptureEntries+7 {
		t.Fatalf("kept %d entries from seq %d, next %d", len(all.Entries), all.Entries[0].Seq, all.NextSeq)
	}
	page := c.read(100, 2)
	if len(page.Entries) != 2 || page.Entries[0].Seq != 101 || page.Entries[0].URL != "https://a.test/101" || page.NextSeq != 102 {
		t.Fatalf("page = %+v", page)
	}
	if end := c.read(all.NextSeq, 10); end.Entries == nil || len(end.Entries) != 0 || end.NextSeq != all.NextSeq {
		t.Fatalf("read past the end = %+v", end)
	}
}

func TestNetworkCaptureBoundsUnfinishedRequests(t *testing.T) {
	c := newNetworkCapture()
	for i := 1; i <= networkCaptureEntries+1; i++ {
		observeJSON(c, "p", "Network.requestWillBeSent", fmt.Sprintf(`{"requestId":"r%d","timestamp":1,"request":{"method":"GET","url":"https://a.test/%d"}}`, i, i))
	}
	got := c.read(0, 10).Entries
	if len(c.pending) != networkCaptureEntries || len(got) != 1 || got[0].URL != "https://a.test/1" || got[0].Timing.DurationMS != nil {
		t.Fatalf("pending %d, recorded %+v", len(c.pending), got)
	}
	c.detach("other")
	if len(c.pending) != networkCaptureEntries {
		t.Fatal("another target's detach ended these requests")
	}
	c.detach("p")
	if got := c.read(1, 1).Entries; len(c.pending) != 0 || len(got) != 1 || got[0].Failure != "target_closed" {
		t.Fatalf("after detach: pending %d, %+v", len(c.pending), got)
	}
}

func TestNetworkCaptureIgnoresUnreadableEvents(t *testing.T) {
	c := newNetworkCapture()
	for _, params := range []string{``, `null`, `[]`, `{"requestId":7}`, `{}`, `{"requestId":"x","timestamp":"no"}`} {
		for _, method := range []string{"Network.requestWillBeSent", "Network.responseReceived", "Network.loadingFinished", "Network.loadingFailed", "Network.other"} {
			observeJSON(c, "p", method, params)
		}
	}
	if len(c.pending) != 0 || len(c.entries) != 0 {
		t.Fatalf("recorded an unreadable event: %d, %+v", len(c.pending), c.entries)
	}
}

func TestNetworkReadNeedsARunningGuardAndTheAgentDriving(t *testing.T) {
	m := newCobrowseSessionManager(filepath.Join(t.TempDir(), "sessions"), 1)
	s := armedEffectSession(t)
	s.effectWatcher.capture = newNetworkCapture()
	s.proc = &cobrowseProc{exited: make(chan struct{})}
	s.state = SessionRunning
	recordRequests(s.effectWatcher.capture, 1, 1)
	m.sessions[s.id] = s

	if st, _ := s.statusBase(); st.NetworkCapture != NetworkCaptureV1 {
		t.Fatalf("status capability = %q", st.NetworkCapture)
	}
	if got, err := m.NetworkRead(s.id, 0, 10); err != nil || len(got.Entries) != 1 {
		t.Fatalf("read = %+v, %v", got, err)
	}
	s.explicitHandoff = true
	if _, err := m.NetworkRead(s.id, 0, 10); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("read while a human drives: %v", err)
	}
	s.explicitHandoff = false
	s.effectWatcher.closed.Store(true)
	if st, _ := s.statusBase(); st.NetworkCapture != "" {
		t.Fatal("a stopped guard still reports the capability")
	}
	s.effectWatcher = nil
	if _, err := m.NetworkRead(s.id, 0, 10); !errors.Is(err, ErrNetworkCaptureUnavailable) {
		t.Fatalf("read without a guard: %v", err)
	}
}
