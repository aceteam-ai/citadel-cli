package appdrive

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const fakeSource = `<?xml version="1.0" encoding="UTF-8"?>
<AppiumAUT>
  <XCUIElementTypeApplication type="XCUIElementTypeApplication" name="Sample" label="Sample" enabled="true" x="0" y="0" width="390" height="844">
    <XCUIElementTypeTextField type="XCUIElementTypeTextField" name="username" label="User" value="someone" enabled="true" x="20" y="100" width="350" height="44" traits="Keyboard Key, Selected"/>
    <XCUIElementTypeSecureTextField type="XCUIElementTypeSecureTextField" name="password" label="Password" value="hunter2" enabled="true" x="20" y="160" width="350" height="44"/>
    <XCUIElementTypeButton type="XCUIElementTypeButton" name="Next" label="Next" enabled="false" x="20" y="220" width="100" height="44"/>
    <XCUIElementTypeButton type="XCUIElementTypeButton" name="Next" label="Next" enabled="true" x="20" y="280" width="100" height="44"/>
  </XCUIElementTypeApplication>
</AppiumAUT>`

var fakePNG = append([]byte("\x89PNG\r\n\x1a\n"), []byte("not-really-pixels")...)

// fakeDriver is a minimal W3C WebDriver server shaped like Appium XCUITest.
type fakeDriver struct {
	mu       sync.Mutex
	calls    []string
	bodies   map[string][]map[string]any
	alert    string
	failNext int // number of source GETs to answer by dropping the connection
	elements map[string]string
}

func newFakeDriver() *fakeDriver {
	return &fakeDriver{
		bodies: map[string][]map[string]any{},
		elements: map[string]string{
			"username": "XCUIElementTypeTextField",
			"password": "XCUIElementTypeSecureTextField",
			"Next":     "XCUIElementTypeButton",
		},
	}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"value": v})
}

func (f *fakeDriver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := r.Method + " " + r.URL.Path
	f.calls = append(f.calls, key)
	var body map[string]any
	if b, _ := io.ReadAll(r.Body); len(b) > 0 {
		_ = json.Unmarshal(b, &body)
	}
	f.bodies[key] = append(f.bodies[key], body)
	p := r.URL.Path
	switch {
	case key == "GET /status":
		reply(w, 200, map[string]any{"ready": true})
	case key == "POST /session":
		reply(w, 200, map[string]any{"sessionId": "s1", "capabilities": map[string]any{}})
	case !strings.HasPrefix(p, "/session/s1"):
		reply(w, 404, map[string]any{"error": "invalid session id", "message": "gone", "stacktrace": "secret\ntrace"})
	case key == "GET /session/s1/source":
		if f.failNext > 0 {
			f.failNext--
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			_ = c.Close()
			return
		}
		reply(w, 200, fakeSource)
	case key == "GET /session/s1/screenshot":
		reply(w, 200, base64.StdEncoding.EncodeToString(fakePNG))
	case key == "POST /session/s1/element":
		using, _ := body["using"].(string)
		value, _ := body["value"].(string)
		if using == "accessibility id" {
			if _, ok := f.elements[value]; ok {
				reply(w, 200, map[string]string{"element-6066-11e4-a52e-4f735466cecf": "el-" + value})
				return
			}
		}
		if using == "xpath" && value == "/*/*[1]/*[4]" {
			reply(w, 200, map[string]string{"element-6066-11e4-a52e-4f735466cecf": "el-Next"})
			return
		}
		reply(w, 404, map[string]any{"error": "no such element", "message": "not found"})
	case strings.HasPrefix(p, "/session/s1/element/") && strings.HasSuffix(p, "/attribute/type"):
		name := strings.TrimPrefix(strings.TrimSuffix(p, "/attribute/type"), "/session/s1/element/el-")
		reply(w, 200, f.elements[name])
	case strings.HasPrefix(p, "/session/s1/element/") && (strings.HasSuffix(p, "/click") || strings.HasSuffix(p, "/value")):
		reply(w, 200, nil)
	case key == "POST /session/s1/back":
		reply(w, 200, nil)
	case key == "GET /session/s1/alert/text":
		if f.alert == "" {
			reply(w, 404, map[string]any{"error": "no such alert", "message": "none"})
			return
		}
		reply(w, 200, f.alert)
	case key == "POST /session/s1/execute/sync":
		script, _ := body["script"].(string)
		args, _ := body["args"].([]any)
		var arg map[string]any
		if len(args) == 1 {
			arg, _ = args[0].(map[string]any)
		}
		if script == "mobile: alert" {
			if f.alert == "" {
				reply(w, 404, map[string]any{"error": "no such alert"})
				return
			}
			if arg["action"] == "getButtons" {
				reply(w, 200, []string{"Don't Allow", "Allow"})
				return
			}
			f.alert = ""
		}
		reply(w, 200, nil)
	case key == "DELETE /session/s1":
		reply(w, 200, nil)
	default:
		reply(w, 404, map[string]any{"error": "unknown command"})
	}
}

func (f *fakeDriver) count(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == key {
			n++
		}
	}
	return n
}

func startFake(t *testing.T) (*fakeDriver, *Session) {
	t.Helper()
	f := newFakeDriver()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, Options{RetryBackoff: time.Millisecond, RequestTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.NewSession(context.Background(), IOS{}, Target{UDID: "SIM-1", BundleID: "com.example.sample"})
	if err != nil {
		t.Fatal(err)
	}
	return f, s
}

func TestNewClientRefusesNonLoopback(t *testing.T) {
	for _, u := range []string{
		"http://192.0.2.10:4723", "https://127.0.0.1:4723", "http://example.com:4723",
		"http://user:pw@127.0.0.1:4723", "http://127.0.0.1:4723/?x=1",
	} {
		if _, err := NewClient(u, Options{}); err == nil {
			t.Errorf("%s: want refusal", u)
		}
	}
	for _, u := range []string{"http://127.0.0.1:4723", "http://localhost:4723/", "http://[::1]:4723/wd/hub"} {
		if _, err := NewClient(u, Options{}); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
}

func TestNewSessionSendsXCUITestCapabilities(t *testing.T) {
	f, s := startFake(t)
	if s.ID() != "s1" {
		t.Fatalf("session id %q", s.ID())
	}
	body := f.bodies["POST /session"][0]
	caps := body["capabilities"].(map[string]any)["alwaysMatch"].(map[string]any)
	if caps["platformName"] != "iOS" || caps["appium:automationName"] != "XCUITest" ||
		caps["appium:udid"] != "SIM-1" || caps["appium:bundleId"] != "com.example.sample" ||
		caps["appium:autoAcceptAlerts"] != false {
		t.Fatalf("caps %v", caps)
	}
}

func TestNewSessionRefusesBadBundleID(t *testing.T) {
	c, _ := NewClient("http://127.0.0.1:1", Options{})
	if _, err := c.NewSession(context.Background(), IOS{}, Target{BundleID: "com.x; rm"}); err == nil {
		t.Fatal("want refusal")
	}
}

func TestSourceNormalizesAndHidesSecureValue(t *testing.T) {
	_, s := startFake(t)
	root, err := s.Source(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if root.Role != "Application" || len(root.Children) != 4 {
		t.Fatalf("root %+v", root)
	}
	user, pw, next1, next2 := root.Children[0], root.Children[1], root.Children[2], root.Children[3]
	if user.Ref != "id:username" || user.Role != "TextField" || user.Value != "someone" ||
		user.Frame != (Frame{20, 100, 350, 44}) || !user.Enabled ||
		len(user.Traits) != 2 || user.Traits[1] != "Selected" {
		t.Fatalf("user %+v", user)
	}
	if !pw.Secure || pw.Value != "" {
		t.Fatalf("secure field leaked: %+v", pw)
	}
	if next1.Ref != "xpath:/*/*[1]/*[3]" || next2.Ref != "xpath:/*/*[1]/*[4]" || next1.Enabled {
		t.Fatalf("duplicate ids must fall back to xpath: %+v %+v", next1, next2)
	}
	out, _ := json.Marshal(root)
	if strings.Contains(string(out), "hunter2") {
		t.Fatal("secure value in JSON")
	}
}

func TestSourceReadIsRetriedOnTransportError(t *testing.T) {
	f, s := startFake(t)
	f.mu.Lock()
	f.failNext = 2
	f.mu.Unlock()
	if _, err := s.Source(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := f.count("GET /session/s1/source"); n != 3 {
		t.Fatalf("source calls %d", n)
	}
}

func TestScreenshotDecodesPNG(t *testing.T) {
	_, s := startFake(t)
	png, err := s.Screenshot(context.Background())
	if err != nil || string(png) != string(fakePNG) {
		t.Fatalf("png %q err %v", png, err)
	}
}

func TestTapByIDAndXPath(t *testing.T) {
	f, s := startFake(t)
	ctx := context.Background()
	if err := s.Tap(ctx, "id:username"); err != nil {
		t.Fatal(err)
	}
	if err := s.Tap(ctx, "xpath:/*/*[1]/*[4]"); err != nil {
		t.Fatal(err)
	}
	if f.count("POST /session/s1/element/el-username/click") != 1 || f.count("POST /session/s1/element/el-Next/click") != 1 {
		t.Fatalf("calls %v", f.calls)
	}
	err := s.Tap(ctx, "id:missing")
	if !IsWebDriverCode(err, "no such element") {
		t.Fatalf("want no such element, got %v", err)
	}
	if err := s.Tap(ctx, "label:Next"); err == nil {
		t.Fatal("want bad ref refusal")
	}
}

func TestTypeRefusesSecureField(t *testing.T) {
	f, s := startFake(t)
	ctx := context.Background()
	err := s.Type(ctx, "id:password", "secret")
	if !errors.Is(err, ErrSecureField) {
		t.Fatalf("want ErrSecureField, got %v", err)
	}
	if f.count("POST /session/s1/element/el-password/value") != 0 {
		t.Fatal("text was sent to a secure field")
	}
	if err := s.Type(ctx, "id:username", "hello"); err != nil {
		t.Fatal(err)
	}
	if got := f.bodies["POST /session/s1/element/el-username/value"][0]["text"]; got != "hello" {
		t.Fatalf("typed %v", got)
	}
}

func TestActionsAreNotRetried(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session" {
			reply(w, 200, map[string]any{"sessionId": "s1"})
			return
		}
		n.Add(1)
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		_ = c.Close()
	}))
	defer srv.Close()
	c, _ := NewClient(srv.URL, Options{RetryBackoff: time.Millisecond})
	s, err := c.NewSession(context.Background(), IOS{}, Target{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Back(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if got := n.Load(); got != 1 {
		t.Fatalf("back sent %d times", got)
	}
}

func TestLaunchTerminateScrollBack(t *testing.T) {
	f, s := startFake(t)
	ctx := context.Background()
	if err := s.Launch(ctx, "com.example.sample"); err != nil {
		t.Fatal(err)
	}
	if err := s.Terminate(ctx, "com.example.sample"); err != nil {
		t.Fatal(err)
	}
	if err := s.Scroll(ctx, Down); err != nil {
		t.Fatal(err)
	}
	if err := s.Scroll(ctx, "sideways"); err == nil {
		t.Fatal("want refusal")
	}
	if err := s.Back(ctx); err != nil {
		t.Fatal(err)
	}
	bodies := f.bodies["POST /session/s1/execute/sync"]
	want := []string{"mobile: launchApp", "mobile: terminateApp", "mobile: scroll"}
	for i, w := range want {
		if bodies[i]["script"] != w {
			t.Fatalf("script %d: %v", i, bodies[i]["script"])
		}
	}
	if arg := bodies[2]["args"].([]any)[0].(map[string]any); arg["direction"] != "down" {
		t.Fatalf("scroll arg %v", arg)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestAlerts(t *testing.T) {
	f, s := startFake(t)
	ctx := context.Background()
	a, err := s.Alert(ctx)
	if err != nil || a != nil {
		t.Fatalf("no alert: %v %v", a, err)
	}
	if err := s.DismissAlert(ctx, "accept"); !errors.Is(err, ErrNoAlert) {
		t.Fatalf("want ErrNoAlert, got %v", err)
	}
	f.mu.Lock()
	f.alert = "Allow notifications?"
	f.mu.Unlock()
	a, err = s.Alert(ctx)
	if err != nil || a.Text != "Allow notifications?" || len(a.Buttons) != 2 {
		t.Fatalf("alert %+v %v", a, err)
	}
	if err := s.DismissAlert(ctx, "Don't Allow"); err != nil {
		t.Fatal(err)
	}
	last := f.bodies["POST /session/s1/execute/sync"]
	arg := last[len(last)-1]["args"].([]any)[0].(map[string]any)
	if arg["action"] != "accept" || arg["buttonLabel"] != "Don't Allow" {
		t.Fatalf("dismiss arg %v", arg)
	}
}

func TestErrorDropsStackTrace(t *testing.T) {
	f := newFakeDriver()
	srv := httptest.NewServer(f)
	defer srv.Close()
	c, _ := NewClient(srv.URL, Options{})
	s := &Session{c: c, id: "gone"}
	_, err := s.RawSource(context.Background())
	if !IsWebDriverCode(err, "invalid session id") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err %v", err)
	}
}

func TestParseSourceBounds(t *testing.T) {
	deep := strings.Repeat("<a>", MaxSourceDepth+1) + strings.Repeat("</a>", MaxSourceDepth+1)
	if _, err := ParseIOSSource([]byte(deep)); err == nil {
		t.Fatal("want depth refusal")
	}
	wide := "<r>" + strings.Repeat("<a/>", MaxSourceNodes) + "</r>"
	if _, err := ParseIOSSource([]byte(wide)); err == nil {
		t.Fatal("want node-count refusal")
	}
	if _, err := ParseIOSSource([]byte("<a></b>")); err == nil {
		t.Fatal("want parse error")
	}
	if _, err := ParseIOSSource(nil); err == nil {
		t.Fatal("want empty refusal")
	}
}

func TestStatus(t *testing.T) {
	f := newFakeDriver()
	srv := httptest.NewServer(f)
	defer srv.Close()
	c, _ := NewClient(srv.URL, Options{})
	ok, err := c.Status(context.Background())
	if err != nil || !ok {
		t.Fatalf("status %v %v", ok, err)
	}
}
