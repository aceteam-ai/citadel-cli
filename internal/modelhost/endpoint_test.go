package modelhost

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

const (
	testKey     = "api-key"
	testControl = "control-token"
)

type served struct {
	host     *Host
	base     string
	port     int
	finished chan error
}

func serveTestEndpoint(t *testing.T, engine *fakeEngine) *served {
	t.Helper()
	h := newTestHost(t, engine)
	listener, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := NewEndpoint(h, listener, testKey, testControl)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	s := &served{host: h, port: listener.Addr().(*net.TCPAddr).Port, finished: make(chan error, 1)}
	s.base = "http://127.0.0.1:" + strconv.Itoa(s.port)
	go func() { s.finished <- endpoint.Serve(ctx) }()
	t.Cleanup(stop)
	return s
}

func (s *served) do(t *testing.T, method, path, body string, edit func(*http.Request)) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequest(method, s.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+testKey)
	if edit != nil {
		edit(request)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(data)
}

func TestEndpointRefusesEveryCallerWithoutTheKeyAndEveryBrowser(t *testing.T) {
	engine := &fakeEngine{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a refused request reached the engine: %s", r.URL.Path)
	})}
	s := serveTestEndpoint(t, engine)
	s.host.Load()
	waitState(t, s.host, StateReady)
	auth := func(value string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Del("Authorization")
			if value != "" {
				r.Header.Set("Authorization", value)
			}
		}
	}
	header := func(name, value string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set(name, value) }
	}
	host := func(value string) func(*http.Request) { return func(r *http.Request) { r.Host = value } }
	chat, models := "/v1/chat/completions", "/v1/models"
	for _, tc := range []struct {
		name, method, path string
		edit               func(*http.Request)
		want               int
	}{
		{"no key", "POST", chat, auth(""), 401},
		{"wrong key", "POST", chat, auth("Bearer nope"), 401},
		{"key without scheme", "POST", chat, auth(testKey), 401},
		{"control token on a model route", "POST", chat, auth("Bearer " + testControl), 401},
		{"api key on a control route", "GET", "/citadel/status", nil, 401},
		{"api key cannot stop the host", "POST", "/citadel/shutdown", nil, 401},
		{"no key on models", "GET", models, auth(""), 401},
		{"a loopback claim is not a credential", "GET", models, func(r *http.Request) {
			r.Header.Del("Authorization")
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
		}, 401},
		{"foreign origin", "POST", chat, header("Origin", "https://evil.example"), 403},
		{"null origin", "POST", chat, header("Origin", "null"), 403},
		{"empty origin", "POST", chat, header("Origin", ""), 403},
		{"same origin page", "GET", models, header("Origin", s.base), 403},
		{"browser preflight", "OPTIONS", chat, func(r *http.Request) {
			r.Header.Del("Authorization")
			r.Header.Set("Origin", "https://evil.example")
		}, 403},
		{"rebound host", "GET", models, host("evil.example:" + strconv.Itoa(s.port)), 403},
		{"host without port", "GET", models, host("127.0.0.1"), 403},
		{"host with another port", "GET", models, host("127.0.0.1:1"), 403},
		{"engine route", "GET", "/props", nil, 404},
		{"engine tools", "POST", "/tools", nil, 404},
		{"path tricks", "POST", "/v1/chat/completions/../../slots", nil, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, body := s.do(t, tc.method, tc.path, `{"model":"example-model"}`, tc.edit)
			if response.StatusCode != tc.want {
				t.Fatalf("status = %d (%s), want %d", response.StatusCode, body, tc.want)
			}
			for name := range response.Header {
				if strings.HasPrefix(name, "Access-Control-") {
					t.Fatalf("CORS header sent: %s", name)
				}
			}
		})
	}
	if response, body := s.do(t, "GET", models, "", host("localhost:"+strconv.Itoa(s.port))); response.StatusCode != 200 {
		t.Fatalf("localhost refused: %d %s", response.StatusCode, body)
	}
}

func TestEndpointListensOnLoopbackOnly(t *testing.T) {
	taken, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	port := taken.Addr().(*net.TCPAddr).Port
	fallback, err := Listen(port)
	if err != nil {
		t.Fatalf("no fallback for a taken port: %v", err)
	}
	defer fallback.Close()
	got := fallback.Addr().(*net.TCPAddr)
	if got.Port == port || !got.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("fallback address = %v", got)
	}
	wide, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wide.Close()
	if _, err := NewEndpoint(New(Config{Model: "m"}), wide, testKey, testControl); err == nil {
		t.Fatal("accepted a listener on every interface")
	}
	if _, err := NewEndpoint(New(Config{Model: "m"}), taken, testKey, testKey); err == nil {
		t.Fatal("accepted one key for both surfaces")
	}
}

func TestEndpointStreamsWithTheEngineKeyAndDropsCallerHeaders(t *testing.T) {
	release := make(chan struct{})
	engine := &fakeEngine{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models/sse" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer engine-key" || r.Header.Get("Cookie") != "" ||
			r.Header.Get("X-Forwarded-For") != "" || !strings.HasPrefix(r.Host, "127.0.0.1:") ||
			string(body) != `{"model":"example-model","stream":true}` {
			t.Errorf("engine saw headers %v host %s body %s", r.Header, r.Host, body)
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "data: two\n\n")
	})}
	s := serveTestEndpoint(t, engine)
	s.host.Load()
	waitState(t, s.host, StateReady)
	request, _ := http.NewRequest("POST", s.base+"/v1/chat/completions", strings.NewReader(`{"model":"example-model","stream":true}`))
	request.Header.Set("Authorization", "Bearer "+testKey)
	request.Header.Set("Cookie", "a=b")
	request.Header.Set("X-Forwarded-For", "10.0.0.1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	// The first event must arrive while the engine is still answering.
	if line, err := reader.ReadString('\n'); err != nil || line != "data: one\n" {
		t.Fatalf("first event = %q, %v", line, err)
	}
	if response.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("the engine's CORS header was passed on")
	}
	close(release)
	if rest, err := io.ReadAll(reader); err != nil || !strings.Contains(string(rest), "data: two") {
		t.Fatalf("rest = %q, %v", rest, err)
	}
}

func TestEndpointListsAShortNameAndWarmsAnUnloadedModel(t *testing.T) {
	engine := &fakeEngine{ready: make(chan struct{})}
	s := serveTestEndpoint(t, engine)
	response, body := s.do(t, "GET", "/v1/models", "", nil)
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil || response.StatusCode != 200 ||
		len(list.Data) != 1 || list.Data[0].ID != "example-model" {
		t.Fatalf("models = %d %s", response.StatusCode, body)
	}
	if engine.starts.Load() != 0 {
		t.Fatal("listing models loaded one")
	}
	if response, _ = s.do(t, "POST", "/v1/chat/completions", `{"model":"other"}`, nil); response.StatusCode != 404 {
		t.Fatalf("unknown model = %d", response.StatusCode)
	}
	if response, _ = s.do(t, "POST", "/v1/chat/completions", `not json`, nil); response.StatusCode != 400 {
		t.Fatalf("bad JSON = %d", response.StatusCode)
	}
	if engine.starts.Load() != 0 {
		t.Fatal("a refused request loaded the model")
	}
	response, body = s.do(t, "POST", "/v1/chat/completions", `{}`, nil)
	if response.StatusCode != 503 || response.Header.Get("Retry-After") == "" || !strings.Contains(body, `"status":"model_warming"`) {
		t.Fatalf("warming = %d %v %s", response.StatusCode, response.Header, body)
	}
	close(engine.ready)
	waitState(t, s.host, StateReady)
}

func TestEndpointExplainsAFailedModel(t *testing.T) {
	s := serveTestEndpoint(t, &fakeEngine{fail: "unable to allocate CUDA0 buffer"})
	s.host.Load()
	waitState(t, s.host, StateFailed)
	response, body := s.do(t, "POST", "/v1/chat/completions", `{}`, nil)
	if response.StatusCode != 503 || !strings.Contains(body, "model_failed") || !strings.Contains(body, "Not enough memory") {
		t.Fatalf("failed model = %d %s", response.StatusCode, body)
	}
}
