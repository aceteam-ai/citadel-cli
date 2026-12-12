package localviewer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsestream"
	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse"
	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse/fakebrowser"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

type harness struct {
	srv    *Server
	svc    *localcobrowse.Service
	fake   *fakebrowser.Fake
	base   string
	opened []string
	dir    string
}

func newHarness(t *testing.T, stream ...cobrowsestream.Session) *harness {
	t.Helper()
	h := &harness{fake: fakebrowser.New(), dir: t.TempDir()}
	h.svc = localcobrowse.New(localcobrowse.Config{
		Browser:   h.fake,
		URLPolicy: func(context.Context, string) error { return nil },
	})
	var sess cobrowsestream.Session
	if len(stream) > 0 {
		sess = stream[0]
	}
	h.srv = New(Config{
		Service:  h.svc,
		Stream:   sess,
		OpenURL:  func(u string) error { h.opened = append(h.opened, u); return nil },
		TokenDir: h.dir,
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.srv.Serve(ln); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.srv.Close)
	h.base = "http://127.0.0.1:" + strconv.Itoa(h.srv.Port())
	return h
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (h *harness) do(t *testing.T, method, path string, hdr map[string]string, cookie bool) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, h.base+path, strings.NewReader("{}"))
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	if cookie {
		req.AddCookie(&http.Cookie{Name: h.srv.cookieName(), Value: h.srv.cookie})
	}
	resp, err := (&http.Client{CheckRedirect: noRedirect}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (h *harness) origin() string { return h.base }

func TestGuardsReturn403(t *testing.T) {
	h := newHarness(t)
	st, _ := h.svc.Start(context.Background(), "", "g", "")
	approve := "/api/sessions/" + st.SessionID + "/approve"
	good := map[string]string{"Origin": h.origin(), csrfHeader: h.srv.bearer}

	cases := []struct {
		name   string
		method string
		path   string
		hdr    map[string]string
		cookie bool
	}{
		{"state without the viewer token", "GET", "/api/state", nil, true},
		{"wrong host (localhost)", "GET", "/api/state", map[string]string{"Host": "localhost:" + strconv.Itoa(h.srv.Port())}, true},
		{"wrong host (rebinding name)", "GET", "/api/state", map[string]string{"Host": "attacker.test:" + strconv.Itoa(h.srv.Port())}, true},
		{"foreign origin GET", "GET", "/api/state", map[string]string{"Origin": "http://attacker.test"}, true},
		{"foreign origin POST", "POST", approve, map[string]string{"Origin": "http://attacker.test", csrfHeader: h.srv.bearer}, true},
		{"cross-site fetch", "POST", approve, map[string]string{"Origin": h.origin(), csrfHeader: h.srv.bearer, "Sec-Fetch-Site": "cross-site"}, true},
		{"missing cookie page", "GET", "/", nil, false},
		{"missing cookie state", "GET", "/api/state", nil, false},
		{"missing cookie POST", "POST", approve, good, false},
		{"missing CSRF", "POST", approve, map[string]string{"Origin": h.origin()}, true},
		{"wrong CSRF", "POST", approve, map[string]string{"Origin": h.origin(), csrfHeader: "nope"}, true},
		{"POST without origin", "POST", approve, map[string]string{csrfHeader: h.srv.bearer}, true},
		{"stream without csrf", "GET", "/api/stream?id=" + st.SessionID, map[string]string{"Origin": h.origin()}, true},
		{"approve-commit without csrf", "POST", "/api/sessions/" + st.SessionID + "/approve-commit", map[string]string{"Origin": h.origin()}, true},
		{"deny-commit cross-site", "POST", "/api/sessions/" + st.SessionID + "/deny-commit", map[string]string{"Origin": h.origin(), csrfHeader: h.srv.bearer, "Sec-Fetch-Site": "cross-site"}, true},
		{"commit shot without csrf", "GET", "/api/sessions/" + st.SessionID + "/commit/x/shot", map[string]string{"Origin": h.origin()}, true},
		{"commit shot without cookie", "GET", "/api/sessions/" + st.SessionID + "/commit/x/shot", map[string]string{"Origin": h.origin(), csrfHeader: h.srv.bearer}, false},
		{"mint from a browser", "POST", "/api/mint", map[string]string{"Origin": h.origin(), "Authorization": "Bearer " + h.srv.mint}, false},
		{"mint without token", "POST", "/api/mint", nil, false},
	}
	for _, c := range cases {
		resp := h.do(t, c.method, c.path, c.hdr, c.cookie)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: want 403, got %d", c.name, resp.StatusCode)
		}
		if resp.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s: CORS header sent", c.name)
		}
	}
	if v := h.svc.Sessions(st.SessionID); v[0].Approval == "approved" {
		t.Fatal("a refused request approved the session")
	}

	// The happy path passes every check.
	if resp := h.do(t, "POST", approve, good, true); resp.StatusCode != http.StatusOK {
		t.Fatalf("approve: %d", resp.StatusCode)
	}
	if v := h.svc.Sessions(st.SessionID); v[0].Approval != "approved" {
		t.Fatal("approve did not take effect")
	}
	resp := h.do(t, "GET", "/", nil, true)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || strings.Contains(string(body), h.srv.bearer) {
		t.Fatalf("index must load with the cookie but never carry the viewer token: %d", resp.StatusCode)
	}
	if r := h.do(t, "GET", "/api/state", map[string]string{csrfHeader: h.srv.bearer}, true); r.StatusCode != 200 {
		t.Fatalf("state with cookie and token: %d", r.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Error("index must forbid framing")
	}
}

func TestCookieOnlyFromSingleUseCode(t *testing.T) {
	h := newHarness(t)
	for _, path := range []string{"/open", "/open?code=", "/open?code=deadbeef"} {
		resp := h.do(t, "GET", path, nil, false)
		if resp.StatusCode != http.StatusForbidden || len(resp.Cookies()) != 0 {
			t.Errorf("%s: want 403 and no cookie, got %d %v", path, resp.StatusCode, resp.Cookies())
		}
	}
	oldCookie, oldBearer := h.srv.secrets()
	link := h.srv.MintURL()
	u, _ := url.Parse(link)
	if u.Host != "127.0.0.1:"+strconv.Itoa(h.srv.Port()) {
		t.Fatalf("link must point at 127.0.0.1: %s", link)
	}
	resp := h.do(t, "GET", u.RequestURI(), nil, false)
	cs := resp.Cookies()
	body, _ := io.ReadAll(resp.Body)
	newCookie, newBearer := h.srv.secrets()
	if resp.StatusCode != http.StatusOK || len(cs) != 1 || !cs[0].HttpOnly || cs[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("exchange: %d %+v", resp.StatusCode, cs)
	}
	if cs[0].Value != newCookie || newCookie == oldCookie || newBearer == oldBearer {
		t.Fatal("each exchange must rotate the cookie and the viewer token")
	}
	if !strings.Contains(string(body), newBearer) {
		t.Fatal("the /open page must carry the new viewer token")
	}
	stale := &http.Cookie{Name: h.srv.cookieName(), Value: oldCookie}
	req, _ := http.NewRequest("GET", h.base+"/", nil)
	req.AddCookie(stale)
	if r, _ := http.DefaultClient.Do(req); r.StatusCode != http.StatusForbidden {
		t.Fatalf("the previous cookie must stop working: %d", r.StatusCode)
	}
	again := h.do(t, "GET", u.RequestURI(), nil, false)
	if again.StatusCode != http.StatusForbidden || len(again.Cookies()) != 0 {
		t.Fatalf("a code must work once: %d %v", again.StatusCode, again.Cookies())
	}

	now := time.Now()
	h.srv.cfg.Now = func() time.Time { return now }
	old := h.srv.MintURL()
	h.srv.cfg.Now = func() time.Time { return now.Add(codeTTL + time.Second) }
	ou, _ := url.Parse(old)
	if r := h.do(t, "GET", ou.RequestURI(), nil, false); r.StatusCode != http.StatusForbidden || len(r.Cookies()) != 0 {
		t.Fatalf("expired code: %d", r.StatusCode)
	}
	h.srv.cfg.Now = time.Now

	// The launch-file path: the navigation comes from a file: page, so it is
	// cross-site; /open alone accepts that.
	nav := h.do(t, "GET", mustRequestURI(t, h.srv.MintURL()), map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate"}, false)
	if nav.StatusCode != http.StatusOK {
		t.Fatalf("launch-file navigation: %d", nav.StatusCode)
	}
}

func mustRequestURI(t *testing.T, link string) string {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	return u.RequestURI()
}

func TestOpenKeepsTheCodeOffTheCommandLine(t *testing.T) {
	h := newHarness(t)
	if err := h.srv.Open(); err != nil {
		t.Fatal(err)
	}
	if len(h.opened) != 1 {
		t.Fatalf("opened %v", h.opened)
	}
	arg := h.opened[0]
	if strings.Contains(arg, "code=") || !strings.HasSuffix(arg, ".html") {
		t.Fatalf("the browser must be opened on a launch file, not the link: %q", arg)
	}
	data, err := os.ReadFile(arg)
	if err != nil || !strings.Contains(string(data), "/open?code=") {
		t.Fatalf("launch file: %v", err)
	}
	if fi, err := os.Stat(arg); err == nil && runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("launch file mode %o", fi.Mode().Perm())
	}
	code := string(data)[strings.Index(string(data), "code=")+5:]
	code = code[:strings.IndexByte(code, '"')]
	if r := h.do(t, "GET", "/open?code="+code, nil, false); r.StatusCode != 200 {
		t.Fatalf("exchange: %d", r.StatusCode)
	}
	if _, err := os.Stat(arg); !os.IsNotExist(err) {
		t.Fatal("the launch file must be removed once its code is used")
	}
}

func TestApproveUnblocksWait(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	st, _ := h.svc.Start(ctx, "", "g", "")
	if _, err := h.svc.Click(ctx, st.SessionID, "#x", nil, nil, "g"); err == nil {
		t.Fatal("click must need approval")
	}
	if v := h.svc.Sessions(st.SessionID); !v[0].ApprovalAsked {
		t.Fatal("the refused write should raise the approval card")
	}
	done := make(chan localcobrowse.WaitResult, 1)
	go func() {
		r, _ := h.svc.Wait(ctx, st.SessionID, "approved", 10*time.Second)
		done <- r
	}()
	time.Sleep(50 * time.Millisecond)
	resp := h.do(t, "POST", "/api/sessions/"+st.SessionID+"/approve", map[string]string{"Origin": h.origin(), csrfHeader: h.srv.bearer}, true)
	if resp.StatusCode != 200 {
		t.Fatalf("approve: %d", resp.StatusCode)
	}
	select {
	case r := <-done:
		if !r.Satisfied {
			t.Fatalf("wait: %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("approving in the viewer did not unblock local_cobrowse_wait")
	}
	if _, err := h.svc.Click(ctx, st.SessionID, "#x", nil, nil, "g"); err != nil {
		t.Fatalf("click after approve: %v", err)
	}
}

func TestTakeControlHandBackAndAddressBar(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	st, _ := h.svc.Start(ctx, "", "g", "")
	hdr := map[string]string{"Origin": h.origin(), csrfHeader: h.srv.bearer}
	if r := h.do(t, "POST", "/api/sessions/"+st.SessionID+"/navigate", hdr, true); r.StatusCode != http.StatusConflict {
		t.Fatalf("address bar must be read-only while the agent drives: %d", r.StatusCode)
	}
	h.do(t, "POST", "/api/sessions/"+st.SessionID+"/take-control", hdr, true)
	if v := h.svc.Sessions(st.SessionID); v[0].Driver != "human" {
		t.Fatal("take control")
	}
	if _, err := h.svc.Screenshot(ctx, st.SessionID, "g"); err == nil {
		t.Fatal("agent screenshot must be refused while the user drives")
	}
	req, _ := http.NewRequest("POST", h.base+"/api/sessions/"+st.SessionID+"/navigate", strings.NewReader(`{"url":"https://example.test/"}`))
	req.Header.Set("Origin", h.origin())
	req.Header.Set(csrfHeader, h.srv.bearer)
	req.AddCookie(&http.Cookie{Name: h.srv.cookieName(), Value: h.srv.cookie})
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != 200 {
		t.Fatalf("navigate while driving: %v %v", err, r)
	}
	h.do(t, "POST", "/api/sessions/"+st.SessionID+"/hand-back", hdr, true)
	if v := h.svc.Sessions(st.SessionID); v[0].Driver != "ai" {
		t.Fatal("hand back")
	}
}

func TestMintAndAttention(t *testing.T) {
	h := newHarness(t)
	link, err := RequestLink(context.Background(), h.dir, nil)
	if err != nil || !strings.HasPrefix(link, h.base+"/open?code=") {
		t.Fatalf("request link: %q %v", link, err)
	}
	h.srv.Attention("cb-1", "start")
	if len(h.opened) != 1 || !strings.HasSuffix(h.opened[0], ".html") {
		t.Fatalf("attention should open the viewer once, opened %d", len(h.opened))
	}
	h.srv.Attention("cb-1", "approval")
	if len(h.opened) != 1 {
		t.Fatal("reopening must be throttled")
	}
	h.srv.Close()
	if _, err := RequestLink(context.Background(), h.dir, nil); err == nil {
		t.Fatal("no viewer after close")
	}
}

func TestServeRefusesNonLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Config{Service: localcobrowse.New(localcobrowse.Config{Browser: fakebrowser.New()})})
	if err := srv.Serve(ln); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	any, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	if err := New(Config{}).Serve(any); err == nil {
		t.Fatal("must refuse anything but 127.0.0.1")
	}
}

// TestOpenExchangeDropsOldViewers checks a successful /open releases the old
// tab's stream claim (its token was just revoked). It covers the case with no
// stream configured; TestOpenExchangeDropsLiveViewerStream covers the live
// stream (#1585).
func TestOpenExchangeDropsOldViewers(t *testing.T) {
	h := newHarness(t)
	h.srv.mu.Lock()
	stream := h.srv.stream
	h.srv.mu.Unlock()
	if stream != nil {
		t.Skip("harness has a live stream")
	}
	// With no stream configured the exchange must still work.
	u, _ := url.Parse(h.srv.MintURL())
	if r := h.do(t, "GET", u.RequestURI(), nil, false); r.StatusCode != 200 {
		t.Fatalf("exchange: %d", r.StatusCode)
	}
}

// TestOpenExchangeDropsLiveViewerStream is the live-stream half of #1585: a
// viewer whose websocket is streaming must be dropped when the /open exchange
// succeeds (its token was just revoked), and ActiveConnections must fall to
// zero.
func TestOpenExchangeDropsLiveViewerStream(t *testing.T) {
	page := newFakeCDPPage(t, 8, 8)
	h := &harness{fake: fakebrowser.New(), dir: t.TempDir()}
	h.svc = localcobrowse.New(localcobrowse.Config{
		Browser:   h.fake,
		URLPolicy: func(context.Context, string) error { return nil },
	})
	h.srv = New(Config{
		Service:  h.svc,
		Stream:   handoffSession{port: page.ln.Addr().(*net.TCPAddr).Port, svc: h.svc},
		OpenURL:  func(u string) error { h.opened = append(h.opened, u); return nil },
		TokenDir: h.dir,
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.srv.Serve(ln); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.srv.Close)
	h.base = "http://127.0.0.1:" + strconv.Itoa(h.srv.Port())

	st, err := h.svc.Start(context.Background(), "", "g", "")
	if err != nil {
		t.Fatal(err)
	}
	hdr := http.Header{"Origin": []string{h.origin()}}
	hdr.Add("Cookie", h.srv.cookieName()+"="+h.srv.cookie)
	u := "ws" + strings.TrimPrefix(h.base, "http") + "/api/stream?id=" + st.SessionID + "&csrf=" + h.srv.bearer
	conn, resp, err := websocket.DefaultDialer.Dial(u, hdr)
	if err != nil {
		t.Fatalf("dial stream: %v", err)
	}
	defer conn.Close()
	if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("stream upgrade: %d", resp.StatusCode)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("stream init frame: %v", err)
	}
	waitActive(t, h.srv.stream, 1)

	// The successful /open exchange must drop the live viewer.
	mu, _ := url.Parse(h.srv.MintURL())
	if r := h.do(t, "GET", mu.RequestURI(), nil, false); r.StatusCode != 200 {
		t.Fatalf("exchange: %d", r.StatusCode)
	}
	waitActive(t, h.srv.stream, 0)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("the dropped viewer must not keep receiving frames")
	}
}

func waitActive(t *testing.T, s *cobrowsestream.StreamHandler, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.ActiveConnections() != want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := s.ActiveConnections(); got != want {
		t.Fatalf("ActiveConnections = %d, want %d", got, want)
	}
}

func TestActivityEndpoint(t *testing.T) {
	h := newHarness(t)
	h.srv.cfg.Activity = func(session string, limit int) ([]localaudit.Record, error) {
		return []localaudit.Record{{Seq: 1, SessionID: session, Actor: "agent", IntendedAction: "click", ResultingAction: "ok"}}, nil
	}
	if r := h.do(t, "GET", "/api/activity?session=cb-9", nil, false); r.StatusCode != http.StatusForbidden {
		t.Fatalf("activity needs the cookie: %d", r.StatusCode)
	}
	if r := h.do(t, "GET", "/api/activity?session=cb-9", nil, true); r.StatusCode != http.StatusForbidden {
		t.Fatalf("activity needs the viewer token too: %d", r.StatusCode)
	}
	r := h.do(t, "GET", "/api/activity?session=cb-9", map[string]string{csrfHeader: h.srv.bearer}, true)
	body, _ := io.ReadAll(r.Body)
	if r.StatusCode != 200 || !strings.Contains(string(body), `"session_id":"cb-9"`) {
		t.Fatalf("activity: %d %s", r.StatusCode, body)
	}
}

func TestSummaryIsForTheOwnersOtherProcessOnly(t *testing.T) {
	h := newHarness(t)
	for name, hdr := range map[string]map[string]string{
		"no token":             nil,
		"wrong token":          {"Authorization": "Bearer nope"},
		"browser with token":   {"Authorization": "Bearer " + h.srv.mint, "Origin": h.origin()},
		"viewer bearer header": {csrfHeader: h.srv.bearer},
	} {
		if resp := h.do(t, "GET", "/api/summary", hdr, true); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: want 403, got %d", name, resp.StatusCode)
		}
	}
	if resp := h.do(t, "GET", "/api/summary", map[string]string{"Authorization": "Bearer " + h.srv.mint}, false); resp.StatusCode != 200 {
		t.Fatalf("summary with the per-launch token: %d", resp.StatusCode)
	}
}

func TestDenyBindsTheCardsDomain(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	st, _ := h.svc.Start(ctx, "http://a.test/", "g", "")
	id := st.SessionID
	good := map[string]string{"Origin": h.origin(), csrfHeader: h.srv.bearer}
	body := func(path, payload string) *http.Response {
		req, _ := http.NewRequest("POST", h.base+path, strings.NewReader(payload))
		for k, v := range good {
			req.Header.Set(k, v)
		}
		req.AddCookie(&http.Cookie{Name: h.srv.cookieName(), Value: h.srv.cookie})
		resp, err := (&http.Client{CheckRedirect: noRedirect}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	// The agent asks about a.test, the human navigates to b.test before the
	// card is answered, and the agent then asks about b.test too. The human
	// answers the first card, which names a.test: the deny must bind to the
	// card's domain, not to the page the session moved to or the last question.
	_, _ = h.svc.Click(ctx, id, "#send", nil, nil, "g")
	if err := h.svc.HumanTakeControl(id); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.HumanNavigate(ctx, id, "http://b.test/"); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.HumanHandBack(id); err != nil {
		t.Fatal(err)
	}
	_, _ = h.svc.Click(ctx, id, "#send", nil, nil, "g")
	if r := body("/api/sessions/"+id+"/deny", `{"domain":"a.test"}`); r.StatusCode != 200 {
		t.Fatalf("deny: %d", r.StatusCode)
	}
	for _, c := range []struct{ u, state string }{{"http://a.test/", "denied"}, {"http://b.test/", "not_requested"}} {
		if err := h.svc.HumanTakeControl(id); err != nil {
			t.Fatal(err)
		}
		if err := h.svc.HumanNavigate(ctx, id, c.u); err != nil {
			t.Fatal(err)
		}
		if err := h.svc.HumanHandBack(id); err != nil {
			t.Fatal(err)
		}
		if v := h.svc.Sessions(id)[0]; v.Approval != c.state {
			t.Fatalf("after a deny bound to the card's domain, %s: approval = %q, want %q (+%v)", c.u, v.Approval, c.state, v)
		}
	}
	// The owner-wide cooldown lands on a.test, so a new session there is denied.
	b2, _ := h.svc.Start(ctx, "http://a.test/", "g", "")
	if _, err := h.svc.Click(ctx, b2.SessionID, "#send", nil, nil, "g"); !errors.Is(err, localcobrowse.ErrApprovalDenied) {
		t.Fatalf("the new session must inherit the deny of the card's domain: %v", err)
	}
}

func TestCommitCardApproveAndDenyThroughViewer(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.fake.Target = &platform.TargetInfo{Resolved: true, Tag: "button", InputType: "submit", Name: "Send", Actionable: true, InForm: true, FormMethod: "post",
		Rect: platform.TargetRect{X: 10, Y: 10, W: 80, H: 30, VW: 800, VH: 600}}
	st, _ := h.svc.Start(ctx, "http://a.test/", "g", "")
	id := st.SessionID
	good := map[string]string{"Origin": h.origin(), csrfHeader: h.srv.bearer}
	body := func(path, payload string) *http.Response {
		req, _ := http.NewRequest("POST", h.base+path, strings.NewReader(payload))
		for k, v := range good {
			req.Header.Set(k, v)
		}
		req.AddCookie(&http.Cookie{Name: h.srv.cookieName(), Value: h.srv.cookie})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	// The viewer approves the domain the card names; commits still ask.
	if r := body("/api/sessions/"+id+"/approve", `{"hours":8,"domain":"a.test"}`); r.StatusCode != 200 {
		t.Fatalf("approve: %d", r.StatusCode)
	}
	if _, err := h.svc.Click(ctx, id, "#send", nil, nil, "g"); !errors.Is(err, localcobrowse.ErrCommitApprovalRequired) {
		t.Fatalf("commit after grant: %v", err)
	}
	c := h.svc.Sessions(id)[0].Commit
	if c == nil || !c.HasShot {
		t.Fatalf("state must carry the commit card: %+v", c)
	}
	shot := h.do(t, "GET", "/api/sessions/"+id+"/commit/"+c.ID+"/shot", map[string]string{csrfHeader: h.srv.bearer, "Origin": h.origin()}, true)
	var sb struct {
		PNG  string `json:"png"`
		Rect struct{ W float64 }
	}
	_ = json.NewDecoder(shot.Body).Decode(&sb)
	if shot.StatusCode != 200 || sb.PNG == "" || sb.Rect.W != 80 || shot.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("shot: %d %+v", shot.StatusCode, sb)
	}
	if r := body("/api/sessions/"+id+"/approve-commit", `{"commit":"stale"}`); r.StatusCode == 200 {
		t.Fatal("a stale card id must not approve")
	}
	if r := body("/api/sessions/"+id+"/approve-commit", `{"commit":"`+c.ID+`"}`); r.StatusCode != 200 {
		t.Fatalf("approve-commit: %d", r.StatusCode)
	}
	clicked := false
	for _, c := range h.fake.Calls {
		if strings.HasPrefix(c, "click") {
			clicked = true
		}
	}
	if !clicked {
		t.Fatalf("approving in the viewer must run the action: %v", h.fake.Calls)
	}
	if v := h.svc.Sessions(id)[0]; v.CommitResult == nil || v.CommitResult.State != "executed" {
		t.Fatalf("the card must show the outcome: %+v", v.CommitResult)
	}
	// Deny path.
	_, _ = h.svc.Click(ctx, id, "#send", nil, nil, "g")
	c = h.svc.Sessions(id)[0].Commit
	if r := body("/api/sessions/"+id+"/deny-commit", `{"commit":"`+c.ID+`"}`); r.StatusCode != 200 {
		t.Fatalf("deny-commit: %d", r.StatusCode)
	}
	if _, err := h.svc.Click(ctx, id, "#send", nil, nil, "g"); !errors.Is(err, localcobrowse.ErrCommitDenied) {
		t.Fatalf("denied: %v", err)
	}
}
