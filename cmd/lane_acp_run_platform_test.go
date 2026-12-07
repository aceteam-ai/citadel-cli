package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/acpsession"
	"github.com/aceteam-ai/citadel-cli/internal/lanesession"
)

const (
	laneTestBearer   = "lane-bearer-0123456789abcdef"
	laneTestSentinel = "device-token-SENTINEL-9f8e7d6c5b4a"
)

type fixedLaneCreds struct{ b lanesession.Bearer }

func (f fixedLaneCreds) Bearer(context.Context, string, string) (lanesession.Bearer, error) {
	return f.b, nil
}

// originLaneCreds is issued for one origin and refuses any other.
type originLaneCreds struct {
	issued string
	b      lanesession.Bearer
	mu     sync.Mutex
	asked  []string
}

func (o *originLaneCreds) Bearer(_ context.Context, origin, _ string) (lanesession.Bearer, error) {
	o.mu.Lock()
	o.asked = append(o.asked, origin)
	o.mu.Unlock()
	if origin != o.issued {
		return lanesession.Bearer{}, lanesession.ErrOriginRefused
	}
	return o.b, nil
}

// laneMCP is a fake platform: a counting MCP endpoint.
type laneMCP struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []laneReq
	// inbox is served once, then empty.
	inbox string
	// heartbeatStatus, when set, is the HTTP status of session_heartbeat calls.
	heartbeatStatus int
}

type laneReq struct {
	auth string
	rpc  string
	tool string
	args map[string]any
	body string
}

func newLaneMCP(t *testing.T) *laneMCP {
	m := &laneMCP{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var q struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.Unmarshal(raw, &q)
		m.mu.Lock()
		m.reqs = append(m.reqs, laneReq{r.Header.Get("Authorization"), q.Method, q.Params.Name, q.Params.Arguments, string(raw)})
		inbox := m.inbox
		hbStatus := m.heartbeatStatus
		if q.Params.Name == "session_inbox" {
			m.inbox = `{"messages":[]}`
		}
		m.mu.Unlock()
		switch q.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "s")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, q.ID)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			if q.Params.Name == "session_heartbeat" && hbStatus != 0 {
				w.WriteHeader(hbStatus)
				return
			}
			text := `{}`
			switch q.Params.Name {
			case "session_register":
				text = `{"lease":{}}`
			case "session_inbox":
				text = inbox
			}
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(q.ID), "result": map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}})
			_, _ = w.Write(b)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *laneMCP) requests() []laneReq {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]laneReq(nil), m.reqs...)
}

func platformDeps(t *testing.T, cap *acpRunCapture, m *laneMCP, creds lanesession.CredentialProvider) laneACPRunDeps {
	d := testACPRunDeps(t, cap, nil)
	d.credentials = func() lanesession.CredentialProvider { return creds }
	d.apiURL = func(flagValue string) string {
		if flagValue != "" {
			return flagValue
		}
		return m.srv.URL
	}
	d.newPlatform = func(c lanesession.HTTPConfig) (lanesession.Platform, error) { return lanesession.NewClient(c) }
	return d
}

func TestLaneACPRunLiveDepsHaveNoLaneCredentialYet(t *testing.T) {
	d := liveLaneACPRunDeps()
	if _, ok := d.credentials().(lanesession.NotProvisioned); !ok {
		t.Fatalf("the production credential provider is %T, want lanesession.NotProvisioned until the sealed lane store exists", d.credentials())
	}
}

// With no lane credential the lane does not start: no harness, no request, and
// the node's device token and an API key in the environment are never used.
func TestLaneACPRunPlatformModeFailsClosedWithoutALaneCredential(t *testing.T) {
	t.Setenv("ACETEAM_API_KEY", laneTestSentinel)
	t.Setenv("ACETEAM_URL", "")
	m := newLaneMCP(t)
	var cap acpRunCapture
	d := platformDeps(t, &cap, m, lanesession.NotProvisioned{})
	built := false
	d.newPlatform = func(lanesession.HTTPConfig) (lanesession.Platform, error) { built = true; return nil, errors.New("x") }
	out, err := execACP(t, d, "", "--harness", "agy", "--session", "lane-a")
	if err == nil || !strings.Contains(err.Error(), "not provisioned") {
		t.Fatalf("err = %v", err)
	}
	if cap.ran || built {
		t.Fatalf("the lane went on after the credential check (supervisor ran=%v, platform client built=%v)", cap.ran, built)
	}
	if n := len(m.requests()); n != 0 {
		t.Fatalf("%d requests were made without a lane credential", n)
	}
	if strings.Contains(out+err.Error(), laneTestSentinel) {
		t.Fatal("the device token or API key leaked into the output")
	}

	// The credential check is first: a bad harness name does not mask it.
	_, err = execACP(t, d, "", "--harness", "nope", "--session", "lane-a")
	if err == nil || !strings.Contains(err.Error(), "not provisioned") {
		t.Fatalf("err = %v", err)
	}
}

// A provider that supplies a bearer is the only way in; the request carries
// that bearer and not the sentinel token from the environment.
func TestLaneACPRunPlatformModeServesTheInboxWithOnlyTheLaneBearer(t *testing.T) {
	t.Setenv("ACETEAM_API_KEY", laneTestSentinel)
	m := newLaneMCP(t)
	m.inbox = `{"messages":[{"msg_id":"sm_1","from_name":"ann","from_ref":"ann~1","body":"do the thing"}]}`
	var cap acpRunCapture
	d := platformDeps(t, &cap, m, fixedLaneCreds{lanesession.NewBearer(laneTestBearer)})
	d.run = func(ctx context.Context, cfg acpsession.Config) error {
		cap.cfg, cap.ran = cfg, true
		p, err := cfg.Work.Next(ctx)
		if err != nil {
			return err
		}
		cfg.Sink.State(acpsession.LaneState{Kind: acpsession.StateBusy})
		cfg.Sink.Event(acpsession.Event{Kind: acpsession.EventMessage, Turn: 1, PromptID: p.ID, Text: "echo:" + p.Text})
		cfg.Work.Done(p, acpsession.TurnResult{Outcome: acpsession.TurnCompleted})
		cfg.Sink.State(acpsession.LaneState{Kind: acpsession.StateIdle})
		return nil
	}
	out, err := execACP(t, d, "", "--harness", "agy", "--session", "lane-a")
	if err != nil {
		t.Fatal(err)
	}
	var tools []string // heartbeats race the inbox read, so they are left out
	var send map[string]any
	for _, r := range m.requests() {
		if r.auth != "Bearer "+laneTestBearer {
			t.Fatalf("request %s %s carried %q", r.rpc, r.tool, r.auth)
		}
		if strings.Contains(r.body, laneTestSentinel) || strings.Contains(r.body, laneTestBearer) {
			t.Fatalf("a credential was sent in a body: %s", r.body)
		}
		if r.rpc == "tools/call" && r.tool != "session_heartbeat" {
			tools = append(tools, r.tool)
			if r.tool == "session_send" {
				send = r.args
			}
		}
	}
	idx := func(name string) int {
		for i, n := range tools {
			if n == name {
				return i
			}
		}
		return -1
	}
	if len(tools) == 0 || tools[0] != "session_register" || idx("session_inbox") < 0 || idx("session_send") < idx("session_inbox") {
		t.Fatalf("tool calls = %v, want register first and the inbox read before the send", tools)
	}
	if send == nil || send["to"] != "ann~1" || send["message"] != "echo:do the thing" || send["reply_to"] != "sm_1" {
		t.Fatalf("reply = %v (tools %v)", send, tools)
	}
	if strings.Contains(out, laneTestBearer) || strings.Contains(out, laneTestSentinel) {
		t.Fatalf("a credential reached stdout: %s", out)
	}
	if cap.cfg.Work == nil || cap.cfg.Sink == nil {
		t.Fatal("the supervisor got no bridge")
	}
}

func TestLaneACPRunModeFlags(t *testing.T) {
	m := newLaneMCP(t)
	p := promptFile(t, "x")
	cases := map[string]struct {
		args []string
		want string
	}{
		"both":               {[]string{"--harness", "agy", "--session", "lane-a", "--prompt-file", p}, "exactly one"},
		"neither":            {[]string{"--harness", "agy"}, "exactly one"},
		"platform flag only": {[]string{"--harness", "agy", "--prompt-file", p, "--api-url", "https://x.example"}, "are for --session"},
		"reply-to only":      {[]string{"--harness", "agy", "--prompt-file", p, "--reply-to", "x"}, "are for --session"},
		"bad lane name":      {[]string{"--harness", "agy", "--session", "Bad Name"}, "invalid lane session name"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var cap acpRunCapture
			d := platformDeps(t, &cap, m, fixedLaneCreds{lanesession.NewBearer(laneTestBearer)})
			_, err := execACP(t, d, "", c.args...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if cap.ran || len(m.requests()) != 0 {
				t.Fatal("something ran despite the refusal")
			}
		})
	}
}

// The platform mode source never names the device token or an API key.
func TestLaneACPRunSourceNamesNoOtherCredential(t *testing.T) {
	src, err := os.ReadFile("lane_acp_run.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"DeviceAPIToken", "device_api_token", "getAPIKeyFromConfig", "ACETEAM_API_KEY", "getDeviceConfigFromFile", "mcpAPIKey"} {
		if strings.Contains(string(src), w) {
			t.Errorf("lane_acp_run.go mentions %q", w)
		}
	}
}

// The origin the provider is asked about is the one the bearer would go to, and
// a provider issued for a different origin stops the lane with zero requests.
func TestLaneACPRunPlatformModeBindsTheBearerToItsOrigin(t *testing.T) {
	m := newLaneMCP(t)
	m.inbox = `{"messages":[]}`
	var cap acpRunCapture
	creds := &originLaneCreds{issued: "https://issued-for.example", b: lanesession.NewBearer(laneTestBearer)}
	d := platformDeps(t, &cap, m, creds)
	_, err := execACP(t, d, "", "--harness", "agy", "--session", "lane-a")
	if err == nil || !errors.Is(err, lanesession.ErrOriginRefused) {
		t.Fatalf("err = %v, want ErrOriginRefused", err)
	}
	if cap.ran || len(m.requests()) != 0 {
		t.Fatalf("the lane went on (ran=%v, requests=%d) against an origin the credential was not issued for", cap.ran, len(m.requests()))
	}
	creds.mu.Lock()
	asked := append([]string(nil), creds.asked...)
	creds.mu.Unlock()
	if len(asked) != 1 || asked[0] != m.srv.URL {
		t.Fatalf("the provider was asked about %v, want exactly [%s]", asked, m.srv.URL)
	}
	// An origin the flag names is the one asked about, not the default.
	creds2 := &originLaneCreds{issued: "https://flag.example", b: lanesession.NewBearer(laneTestBearer)}
	d2 := platformDeps(t, &cap, m, creds2)
	d2.newPlatform = func(lanesession.HTTPConfig) (lanesession.Platform, error) {
		return nil, errors.New("no network in this test")
	}
	_, err = execACP(t, d2, "", "--harness", "agy", "--session", "lane-a", "--api-url", "https://flag.example/")
	if errors.Is(err, lanesession.ErrOriginRefused) {
		t.Fatalf("the flag's origin was not the one asked about: %v", err)
	}
	creds2.mu.Lock()
	defer creds2.mu.Unlock()
	if len(creds2.asked) == 0 || creds2.asked[0] != "https://flag.example" {
		t.Fatalf("asked %v", creds2.asked)
	}
}

// A credential refused while a turn is running stops the supervisor at once.
func TestLaneACPRunPlatformModeStopsWhenTheCredentialIsRefusedMidTurn(t *testing.T) {
	m := newLaneMCP(t)
	m.inbox = `{"messages":[{"msg_id":"sm_1","from_name":"ann","body":"work"}]}`
	m.heartbeatStatus = http.StatusUnauthorized
	var cap acpRunCapture
	d := platformDeps(t, &cap, m, fixedLaneCreds{lanesession.NewBearer(laneTestBearer)})
	d.run = func(ctx context.Context, cfg acpsession.Config) error {
		cap.ran = true
		if _, err := cfg.Work.Next(ctx); err != nil {
			return err
		}
		<-ctx.Done() // a long turn: only the lane failing can end it
		return nil
	}
	done := make(chan error, 1)
	go func() { _, err := execACP(t, d, "", "--harness", "agy", "--session", "lane-a"); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the lane kept running after its credential was refused")
	}
}
