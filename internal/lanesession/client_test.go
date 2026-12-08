package lanesession

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const secretBearer = "lane-secret-0123456789abcdef"

type fixedCreds struct {
	b   Bearer
	err error
}

func (f fixedCreds) Bearer(context.Context, string, string) (Bearer, error) { return f.b, f.err }

// originCreds is issued for one origin and refuses any other, as a real
// provider must. It records every origin it is asked about.
type originCreds struct {
	mu     sync.Mutex
	issued string
	b      Bearer
	asked  []string
}

func (o *originCreds) Bearer(_ context.Context, origin, lane string) (Bearer, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.asked = append(o.asked, origin)
	if origin != o.issued {
		return Bearer{}, ErrOriginRefused
	}
	return o.b, nil
}

func (o *originCreds) origins() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.asked...)
}

// recorded is one HTTP request the fake platform saw.
type recorded struct {
	Method  string
	Header  http.Header
	RPC     string // JSON-RPC method
	Tool    string
	Args    map[string]any
	Meta    map[string]any
	RawBody string
}

type toolReply struct {
	text    string
	isError bool
	extra   int
	status  int
	body    string
	sse     bool
	delay   time.Duration
	huge    int
}

type fakeMCP struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	reqs   []recorded
	tools  map[string]toolReply
	status map[string]int // by rpc method, overrides everything
}

func newFakeMCP(t *testing.T) *fakeMCP {
	f := &fakeMCP{t: t, tools: map[string]toolReply{}, status: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMCP) handle(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
			Meta      map[string]any `json:"_meta"`
		} `json:"params"`
	}
	_ = json.Unmarshal(raw, &m)
	rec := recorded{Method: r.Method, Header: r.Header.Clone(), RPC: m.Method, Tool: m.Params.Name, Args: m.Params.Arguments, Meta: m.Params.Meta, RawBody: string(raw)}
	f.mu.Lock()
	f.reqs = append(f.reqs, rec)
	st := f.status[m.Method]
	rep, haveRep := f.tools[m.Params.Name]
	f.mu.Unlock()
	if st != 0 {
		w.WriteHeader(st)
		// A hostile or careless server may echo what it was sent.
		_, _ = io.WriteString(w, "echo: "+r.Header.Get("Authorization"))
		return
	}
	switch m.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "sess-1")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","capabilities":{}}}`, m.ID)
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/call":
		if !haveRep {
			rep = toolReply{text: "{}"}
		}
		if rep.delay > 0 {
			time.Sleep(rep.delay)
		}
		if rep.status != 0 {
			w.WriteHeader(rep.status)
			_, _ = io.WriteString(w, rep.body+" echo: "+r.Header.Get("Authorization"))
			return
		}
		content := []map[string]any{{"type": "text", "text": rep.text}}
		for i := 0; i < rep.extra; i++ {
			content = append(content, map[string]any{"type": "text", "text": "drained message"})
		}
		if rep.huge > 0 {
			content[0]["text"] = strings.Repeat("x", rep.huge)
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(m.ID), "result": map[string]any{"content": content, "isError": rep.isError}})
		if rep.sse {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}
}

func (f *fakeMCP) requests() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.reqs...)
}

func (f *fakeMCP) calls(tool string) []recorded {
	var out []recorded
	for _, r := range f.requests() {
		if r.RPC == "tools/call" && r.Tool == tool {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeMCP) client(t *testing.T, mut func(*HTTPConfig)) *Client {
	t.Helper()
	cfg := HTTPConfig{BaseURL: f.srv.URL, Credentials: fixedCreds{b: NewBearer(secretBearer)}}
	if mut != nil {
		mut(&cfg)
	}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClientMapsEachOperationToItsSessionTool(t *testing.T) {
	f := newFakeMCP(t)
	f.tools["session_register"] = toolReply{text: `{"lease":{"name":"lane-a"}}`}
	f.tools["session_inbox"] = toolReply{text: `{"session":"lane-a","messages":[{"msg_id":"sm_1","from_name":"ann","from_ref":"ann~1","body":"do it"}],"remaining_pending":0}`}
	c := f.client(t, nil)
	ctx := context.Background()
	if err := c.Register(ctx, "lane-a"); err != nil {
		t.Fatal(err)
	}
	in, err := c.Inbox(ctx, "lane-a")
	if err != nil || len(in.Messages) != 1 || in.Messages[0] != (InboxMessage{ID: "sm_1", From: "ann", FromRef: "ann~1", Body: "do it"}) {
		t.Fatalf("inbox = %+v %v", in, err)
	}
	if err := c.Heartbeat(ctx, "lane-a", Heartbeat{State: "busy"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Heartbeat(ctx, "lane-a", Heartbeat{State: "blocked", Reason: "quota_exhausted"}); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"auth_required", "crash_loop", "Quota Exhausted"} {
		if err := c.Heartbeat(ctx, "lane-a", Heartbeat{State: "blocked", Reason: reason}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.AppendEvents(ctx, "lane-a", testUUID, []map[string]any{{"type": "progress", "text": "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(ctx, "lane-a", Outgoing{To: "ann~1", Body: "answer", ReplyTo: "sm_1"}); err != nil {
		t.Fatal(err)
	}

	// One handshake for all of it.
	var inits, initialized int
	for _, r := range f.requests() {
		switch r.RPC {
		case "initialize":
			inits++
		case "notifications/initialized":
			initialized++
		}
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+secretBearer || r.Header.Get("X-AceTeam-Session") != "lane-a" {
			t.Fatalf("request %+v has the wrong method or headers", r)
		}
		if r.RPC != "initialize" && r.Header.Get("Mcp-Session-Id") != "sess-1" && r.RPC != "initialize" {
			t.Fatalf("request %s did not carry the MCP session", r.RPC)
		}
	}
	if inits != 1 || initialized != 1 {
		t.Fatalf("handshake ran %d/%d times", inits, initialized)
	}
	// Every tool call asks the platform not to drain the inbox onto its result.
	for _, r := range f.requests() {
		if r.RPC == "tools/call" && r.Meta["ai.aceteam/inbox"] != "off" {
			t.Fatalf("tool call %s does not switch the inbox drain off: %v", r.Tool, r.Meta)
		}
	}
	reg := f.calls("session_register")[0].Args
	if reg["name"] != "lane-a" || reg["takeover"] != false {
		t.Fatalf("register args = %v", reg)
	}
	ib := f.calls("session_inbox")[0].Args
	if ib["limit"] != float64(1) || ib["drain"] != true || ib["format"] != "json" {
		t.Fatalf("inbox args = %v", ib)
	}
	hb := f.calls("session_heartbeat")
	if hb[0].Args["state"] != "busy" || hb[0].Args["session_id"] != nil {
		t.Fatalf("busy heartbeat args = %v", hb[0].Args)
	}
	if hb[0].Args["name"] != nil {
		t.Fatalf("a heartbeat must not carry a name: %v", hb[0].Args)
	}
	if hb[1].Args["state"] != "blocked" || hb[1].Args["blocked_on"] != "external:quota_exhausted" || hb[1].Args["session_id"] != nil {
		t.Fatalf("blocked heartbeat args = %v", hb[1].Args)
	}
	// Every block reason the lane reports is in the platform's accepted grammar;
	// one outside it is sent as "unknown" rather than silently ignored.
	for i, want := range []string{"external:auth_required", "external:crash_loop", "external:unknown"} {
		if got := hb[2+i].Args["blocked_on"]; got != want {
			t.Fatalf("blocked_on for reason %d = %v, want %s", i, got, want)
		}
	}
	ev := f.calls("session_event_append")[0].Args
	if ev["session_id"] != testUUID {
		t.Fatalf("append args = %v", ev)
	}
	sd := f.calls("session_send")[0].Args
	if sd["to"] != "ann~1" || sd["message"] != "answer" || sd["reply_to"] != "sm_1" || sd["on_unreachable"] != "refuse" {
		t.Fatalf("send args = %v", sd)
	}
}

// No credential: nothing is sent, whatever is asked, and the error says why.
func TestNoCredentialMeansNoRequestAtAll(t *testing.T) {
	f := newFakeMCP(t)
	for name, creds := range map[string]CredentialProvider{
		"not provisioned": NotProvisioned{},
		"provider error":  fixedCreds{err: errors.New("disk on fire")},
		"empty":           fixedCreds{b: NewBearer("")},
		"newline":         fixedCreds{b: NewBearer("abc\r\nX-Evil: 1")},
		"space":           fixedCreds{b: NewBearer("a b")},
	} {
		t.Run(name, func(t *testing.T) {
			c := f.client(t, func(h *HTTPConfig) { h.Credentials = creds })
			ctx := context.Background()
			errs := []error{
				c.Register(ctx, "lane-a"),
				c.Heartbeat(ctx, "lane-a", Heartbeat{State: "idle"}),
				c.AppendEvents(ctx, "lane-a", testUUID, []map[string]any{{"type": "progress"}}),
				c.Send(ctx, "lane-a", Outgoing{To: "x", Body: "y"}),
			}
			_, e := c.Inbox(ctx, "lane-a")
			for _, err := range append(errs, e) {
				if !errors.Is(err, ErrNotProvisioned) {
					t.Fatalf("err = %v, want ErrNotProvisioned", err)
				}
			}
			if n := len(f.requests()); n != 0 {
				t.Fatalf("%d requests were made without a credential", n)
			}
		})
	}
	if err := CheckCredential(context.Background(), NotProvisioned{}, "https://aceteam.example", "lane-a"); !errors.Is(err, ErrNotProvisioned) {
		t.Fatalf("CheckCredential = %v", err)
	}
	if err := CheckCredential(context.Background(), fixedCreds{b: NewBearer(secretBearer)}, "https://aceteam.example", "lane-a"); err != nil {
		t.Fatalf("CheckCredential control = %v", err)
	}
}

// The bearer is in the Authorization header and nowhere else: not in errors,
// not in formatted output, not in logs, not in what the platform is sent.
func TestBearerNeverAppearsInErrorsFormattingOrBodies(t *testing.T) {
	b := NewBearer(secretBearer)
	for _, s := range []string{fmt.Sprint(b), fmt.Sprintf("%v %+v %#v %s %q %x", b, b, b, b, b, b), fmt.Sprint(&b), fmt.Sprint([]Bearer{b}), fmt.Sprint(struct{ B Bearer }{b})} {
		if strings.Contains(s, secretBearer) {
			t.Fatalf("formatting leaked the bearer: %s", s)
		}
	}
	if j, _ := json.Marshal(map[string]any{"b": b, "p": &b}); strings.Contains(string(j), secretBearer) {
		t.Fatalf("JSON leaked the bearer: %s", j)
	}

	f := newFakeMCP(t)
	f.tools["session_send"] = toolReply{status: 500, body: "oops"}
	f.tools["session_heartbeat"] = toolReply{status: 401, body: "no"}
	f.tools["session_event_append"] = toolReply{isError: true, text: "bad " + secretBearer}
	c := f.client(t, nil)
	ctx := context.Background()
	var all []string
	for _, err := range []error{
		c.Send(ctx, "lane-a", Outgoing{To: "ann", Body: "x"}),
		c.Heartbeat(ctx, "lane-a", Heartbeat{State: "idle"}),
		c.AppendEvents(ctx, "lane-a", testUUID, []map[string]any{{"type": "progress"}}),
	} {
		if err == nil {
			t.Fatal("expected an error")
		}
		all = append(all, err.Error())
	}
	// A bridge using this client logs only error kinds; the same holds here.
	if strings.Contains(strings.Join(all, "\n"), secretBearer) || strings.Contains(strings.Join(all, "\n"), "echo") {
		t.Fatalf("errors leaked: %v", all)
	}
	for _, r := range f.requests() {
		if strings.Contains(r.RawBody, secretBearer) {
			t.Fatalf("the bearer was sent in a body: %s", r.RawBody)
		}
	}
}

func TestErrorKinds(t *testing.T) {
	f := newFakeMCP(t)
	c := f.client(t, nil)
	ctx := context.Background()
	f.tools["session_send"] = toolReply{status: 401}
	if k := KindOf(c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"})); k != KindUnauthorized {
		t.Fatalf("401 = %q", k)
	}
	f.tools["session_send"] = toolReply{status: 403}
	if k := KindOf(c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"})); k != KindUnauthorized {
		t.Fatalf("403 = %q", k)
	}
	f.tools["session_send"] = toolReply{status: 429}
	if k := KindOf(c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"})); k != KindTransient {
		t.Fatalf("429 = %q", k)
	}
	f.tools["session_send"] = toolReply{status: 503}
	if k := KindOf(c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"})); k != KindTransient {
		t.Fatalf("503 = %q", k)
	}
	f.tools["session_send"] = toolReply{status: 400}
	if k := KindOf(c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"})); k != KindRejected {
		t.Fatalf("400 = %q", k)
	}
	f.tools["session_send"] = toolReply{isError: true, text: "refused"}
	if k := KindOf(c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"})); k != KindRejected {
		t.Fatalf("isError = %q", k)
	}
	if k := KindOf(c.Send(ctx, "Bad Lane", Outgoing{To: "a", Body: "b"})); k != KindInvalid {
		t.Fatalf("bad lane = %q", k)
	}
	if k := KindOf(c.Send(ctx, "lane-a", Outgoing{To: "a b", Body: "b"})); k != KindInvalid {
		t.Fatalf("bad target = %q", k)
	}
	if k := KindOf(c.Heartbeat(ctx, "lane-a", Heartbeat{State: "sleeping"})); k != KindInvalid {
		t.Fatalf("bad state = %q", k)
	}
	if k := KindOf(c.AppendEvents(ctx, "lane-a", "not-a-uuid", []map[string]any{{"type": "x"}})); k != KindInvalid {
		t.Fatalf("bad session id = %q", k)
	}
	f.tools["session_register"] = toolReply{text: `{"nothing":true}`}
	if k := KindOf(c.Register(ctx, "lane-a")); k != KindProtocol {
		t.Fatalf("register without a lease = %q", k)
	}
	f.tools["session_inbox"] = toolReply{text: `not json`}
	if _, err := c.Inbox(ctx, "lane-a"); KindOf(err) != KindProtocol {
		t.Fatalf("garbage inbox = %v", err)
	}
}

func TestRedirectsAreNeverFollowed(t *testing.T) {
	var hits int
	var auth string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		auth = r.Header.Get("Authorization")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, err := NewClient(HTTPConfig{BaseURL: srv.URL, Credentials: fixedCreds{b: NewBearer(secretBearer)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Register(context.Background(), "lane-a"); err == nil {
		t.Fatal("a redirect was followed")
	}
	if hits != 0 || auth != "" {
		t.Fatalf("the redirect target got %d requests (auth %q)", hits, auth)
	}
}

func TestEveryCallHasADeadline(t *testing.T) {
	f := newFakeMCP(t)
	f.tools["session_send"] = toolReply{delay: 2 * time.Second}
	c := f.client(t, func(h *HTTPConfig) { h.CallTimeout = 100 * time.Millisecond })
	start := time.Now()
	err := c.Send(context.Background(), "lane-a", Outgoing{To: "a", Body: "b"})
	if KindOf(err) != KindTransient || time.Since(start) > time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
}

func TestResponsesAreBounded(t *testing.T) {
	f := newFakeMCP(t)
	// Otherwise valid inbox JSON, so only the size limit can refuse it.
	f.tools["session_inbox"] = toolReply{text: `{"messages":[{"msg_id":"m1","from_name":"ann","body":"` + strings.Repeat("x", 5000) + `"}]}`}
	small := f.client(t, func(h *HTTPConfig) { h.MaxResponseBytes = 1000 })
	if _, err := small.Inbox(context.Background(), "lane-a"); KindOf(err) != KindProtocol {
		t.Fatalf("err = %v, want a protocol error for an oversized response", err)
	}
	// Control: the same response is accepted under a larger limit.
	big := f.client(t, func(h *HTTPConfig) { h.MaxResponseBytes = 1 << 20 })
	if in, err := big.Inbox(context.Background(), "lane-a"); err != nil || len(in.Messages) != 1 {
		t.Fatalf("control: %+v %v", in, err)
	}
}

func TestEventStreamResponsesAreParsed(t *testing.T) {
	f := newFakeMCP(t)
	f.tools["session_register"] = toolReply{text: `{"lease":{}}`, sse: true}
	c := f.client(t, nil)
	if err := c.Register(context.Background(), "lane-a"); err != nil {
		t.Fatal(err)
	}
}

// Content the platform appended to a result (a drained inbox message) is
// reported, never silently dropped.
func TestExtraContentBlocksAreReportedAsAnAnomaly(t *testing.T) {
	f := newFakeMCP(t)
	f.tools["session_send"] = toolReply{text: "{}", extra: 2}
	var mu sync.Mutex
	var kinds []string
	c := f.client(t, func(h *HTTPConfig) {
		h.OnAnomaly = func(k string) { mu.Lock(); kinds = append(kinds, k); mu.Unlock() }
	})
	if err := c.Send(context.Background(), "lane-a", Outgoing{To: "a", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(kinds) != 1 || kinds[0] != "extra_content" {
		t.Fatalf("anomalies = %v", kinds)
	}
}

func TestADroppedMCPSessionIsRenegotiated(t *testing.T) {
	f := newFakeMCP(t)
	c := f.client(t, nil)
	ctx := context.Background()
	if err := c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.status["tools/call"] = http.StatusNotFound
	f.mu.Unlock()
	if err := c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"}); KindOf(err) != KindTransient {
		t.Fatalf("err = %v", err)
	}
	f.mu.Lock()
	delete(f.status, "tools/call")
	f.mu.Unlock()
	if err := c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	inits := 0
	for _, r := range f.requests() {
		if r.RPC == "initialize" {
			inits++
		}
	}
	if inits != 2 {
		t.Fatalf("handshakes = %d, want a new one after the session was dropped", inits)
	}
}

func TestSendIsASingleAttempt(t *testing.T) {
	f := newFakeMCP(t)
	f.tools["session_send"] = toolReply{status: 500}
	c := f.client(t, nil)
	if err := c.Send(context.Background(), "lane-a", Outgoing{To: "a", Body: "b"}); err == nil {
		t.Fatal("expected an error")
	}
	if n := len(f.calls("session_send")); n != 1 {
		t.Fatalf("send was attempted %d times", n)
	}
}

func TestInboxTokensAreBounded(t *testing.T) {
	f := newFakeMCP(t)
	long := strings.Repeat("a", 500)
	f.tools["session_inbox"] = toolReply{text: fmt.Sprintf(`{"messages":[{"msg_id":%q,"from_name":"has space","from_ref":"ok\nline","body":"b"}],"supervised":true}`, long)}
	c := f.client(t, nil)
	in, err := c.Inbox(context.Background(), "lane-a")
	if err != nil || !in.Supervised || len(in.Messages) != 1 {
		t.Fatalf("%+v %v", in, err)
	}
	if m := in.Messages[0]; m.ID != "" || m.From != "" || m.FromRef != "" || m.Body != "b" {
		t.Fatalf("unsafe tokens were passed on: %+v", m)
	}
}

func TestNewClientValidatesTheBaseURL(t *testing.T) {
	ok := fixedCreds{b: NewBearer(secretBearer)}
	for _, u := range []string{"https://aceteam.example", "http://127.0.0.1:8080", "http://localhost:3000", "http://[::1]:9"} {
		if _, err := NewClient(HTTPConfig{BaseURL: u, Credentials: ok}); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"http://aceteam.example", "ftp://x", "https://u:p@aceteam.example", "https://aceteam.example/path", "https://aceteam.example?x=1", "", "https://", "http://10.0.0.1"} {
		if _, err := NewClient(HTTPConfig{BaseURL: u, Credentials: ok}); err == nil {
			t.Errorf("%q was accepted", u)
		}
	}
	if _, err := NewClient(HTTPConfig{BaseURL: "https://aceteam.example"}); err == nil {
		t.Error("a client without a credential provider was accepted")
	}
}

// The provider is asked about exactly the configured origin, for the start
// check and for every call.
func TestProviderReceivesExactlyTheConfiguredOrigin(t *testing.T) {
	f := newFakeMCP(t)
	f.tools["session_register"] = toolReply{text: `{"lease":{}}`}
	creds := &originCreds{issued: f.srv.URL, b: NewBearer(secretBearer)}
	c := f.client(t, func(h *HTTPConfig) { h.Credentials = creds })
	if c.Origin() != f.srv.URL {
		t.Fatalf("Origin = %q, want %q", c.Origin(), f.srv.URL)
	}
	ctx := context.Background()
	if err := CheckCredential(ctx, creds, c.Origin(), "lane-a"); err != nil {
		t.Fatal(err)
	}
	if err := c.Register(ctx, "lane-a"); err != nil {
		t.Fatal(err)
	}
	if err := c.Heartbeat(ctx, "lane-a", Heartbeat{State: "idle"}); err != nil {
		t.Fatal(err)
	}
	got := creds.origins()
	if len(got) < 3 {
		t.Fatalf("asked %v", got)
	}
	for _, o := range got {
		if o != f.srv.URL {
			t.Fatalf("the provider was asked about %q, want exactly %q", o, f.srv.URL)
		}
	}
}

func TestOriginIsNormalizedToSchemeAndHost(t *testing.T) {
	for in, want := range map[string]string{
		"https://Aceteam.Example":      "https://aceteam.example",
		"https://aceteam.example/":     "https://aceteam.example",
		"HTTPS://aceteam.example:8443": "https://aceteam.example:8443",
		"http://127.0.0.1:9":           "http://127.0.0.1:9",
	} {
		got, err := Origin(in)
		if err != nil || got != want {
			t.Errorf("Origin(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// A provider that was issued the credential for another origin stops the lane:
// nothing is sent anywhere, not even a handshake.
func TestProviderRefusingTheOriginStopsTheLaneWithZeroRequests(t *testing.T) {
	f := newFakeMCP(t)
	creds := &originCreds{issued: "https://the-issued-origin.example", b: NewBearer(secretBearer)}
	c := f.client(t, func(h *HTTPConfig) { h.Credentials = creds })
	ctx := context.Background()
	if err := CheckCredential(ctx, creds, c.Origin(), "lane-a"); !errors.Is(err, ErrOriginRefused) || !errors.Is(err, ErrNotProvisioned) {
		t.Fatalf("CheckCredential = %v", err)
	}
	errs := []error{c.Register(ctx, "lane-a"), c.Heartbeat(ctx, "lane-a", Heartbeat{State: "idle"}), c.Send(ctx, "lane-a", Outgoing{To: "a", Body: "b"})}
	_, e := c.Inbox(ctx, "lane-a")
	for _, err := range append(errs, e) {
		if !errors.Is(err, ErrOriginRefused) {
			t.Fatalf("err = %v, want ErrOriginRefused", err)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Fatalf("%d requests reached a platform the credential was not issued for", n)
	}
}

// A bearer held in an unexported struct field, where fmt cannot call its
// methods, still does not print.
func TestBearerInAStructFieldDoesNotPrint(t *testing.T) {
	type holder struct {
		b Bearer
		p *Bearer
	}
	b := NewBearer(secretBearer)
	h := holder{b: b, p: &b}
	for _, s := range []string{fmt.Sprintf("%v", h), fmt.Sprintf("%+v", h), fmt.Sprintf("%#v", h), fmt.Sprintf("%v", []any{h})} {
		if strings.Contains(s, secretBearer) {
			t.Fatalf("a struct holding a Bearer printed it: %s", s)
		}
	}
	if (Bearer{}).Valid() || (Bearer{}).Reveal() != "" {
		t.Fatal("the zero Bearer must be unusable")
	}
}
