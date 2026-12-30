package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSend_RequestContract locks in the request body, auth headers, method,
// and route path used by the device-token notification endpoint.
func TestSend_RequestContract(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
		gotAuth   string
		gotSource string
		gotCT     string
		gotBody   []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotSource = r.Header.Get(headerFabricSource)
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Token: "tok-123"})
	res, err := c.Send(context.Background(), Notification{
		Title:          "Approval needed",
		Body:           "Agent on citadel-01 wants to deploy",
		Target:         TargetChat,
		ConversationID: "conv-abc",
	})
	if err != nil {
		t.Fatalf("Send returned error: %v", err)
	}
	if !res.Accepted || res.StatusCode != http.StatusOK {
		t.Fatalf("expected accepted 200, got %+v", res)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != defaultNotifyPath {
		t.Errorf("path = %q, want %q", gotPath, defaultNotifyPath)
	}
	if gotAuth != "Bearer tok-123" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer tok-123")
	}
	if gotSource != fabricSourceValue {
		t.Errorf("%s = %q, want %q", headerFabricSource, gotSource, fabricSourceValue)
	}
	if gotCT != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotCT)
	}

	var sent map[string]any
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatalf("body not JSON: %v (%s)", err, gotBody)
	}
	want := map[string]any{
		"title":           "Approval needed",
		"body":            "Agent on citadel-01 wants to deploy",
		"target":          "chat",
		"conversation_id": "conv-abc",
	}
	for k, v := range want {
		if sent[k] != v {
			t.Errorf("body[%q] = %v, want %v", k, sent[k], v)
		}
	}
	// Org must NOT be in the body — it is carried by the auth token.
	if _, ok := sent["org_id"]; ok {
		t.Errorf("body unexpectedly contains org_id; org scope comes from the token")
	}
}

// TestSend_OmitsOptionalFields confirms omitempty: a minimal notification
// sends only title+body, so the JSON surface to reconcile stays small.
func TestSend_OmitsOptionalFields(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Token: "t"})
	if _, err := c.Send(context.Background(), Notification{Title: "Hi", Body: "There"}); err != nil {
		t.Fatalf("Send error: %v", err)
	}

	var sent map[string]any
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatalf("body not JSON: %v", err)
	}
	if _, ok := sent["target"]; ok {
		t.Errorf("target should be omitted when empty")
	}
	if _, ok := sent["conversation_id"]; ok {
		t.Errorf("conversation_id should be omitted when empty")
	}
	if _, ok := sent["channel"]; ok {
		t.Errorf("channel should be omitted when empty")
	}
	if _, ok := sent["severity"]; ok {
		t.Errorf("severity should be omitted when empty")
	}
}

func TestSend_ChannelAndSeverity(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	client := NewClient(Config{BaseURL: srv.URL, Token: "test-token"})
	for _, tc := range []struct {
		name     string
		channel  Channel
		severity Severity
	}{
		{name: "telegram critical", channel: ChannelTelegram, severity: SeverityCritical},
		{name: "push warning", channel: ChannelPush, severity: SeverityWarning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.Send(context.Background(), Notification{
				Title: "Action", Body: "Review", Channel: tc.channel, Severity: tc.severity,
			})
			if err != nil {
				t.Fatalf("Send: %v", err)
			}
			var body map[string]any
			if err := json.Unmarshal(gotBody, &body); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			if body["channel"] != string(tc.channel) || body["severity"] != string(tc.severity) {
				t.Fatalf("request channel/severity = %v/%v, want %q/%q", body["channel"], body["severity"], tc.channel, tc.severity)
			}
		})
	}
}

// TestSend_BackendErrorIsNotAccepted ensures a non-2xx is surfaced as an error
// and Accepted is false (so a HITL caller doesn't think a push went out).
func TestSend_BackendErrorIsNotAccepted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("revoked"))
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL, Token: "t"})
	res, err := c.Send(context.Background(), Notification{Title: "a", Body: "b"})
	if err == nil {
		t.Fatal("expected error on 403")
	}
	if res == nil || res.Accepted {
		t.Fatalf("expected not-accepted result, got %+v", res)
	}
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("StatusCode = %d, want 403", res.StatusCode)
	}
	if !strings.Contains(err.Error(), "delivery was not accepted (HTTP 403): revoked") {
		t.Errorf("error = %q, want clear refusal with status and reason", err)
	}
}

func TestSend_TelegramHandoffFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("telegram handoff failed"))
	}))
	defer srv.Close()

	client := NewClient(Config{BaseURL: srv.URL, Token: "test-token"})
	result, err := client.Send(context.Background(), Notification{
		Title: "Action", Body: "Review", Channel: ChannelTelegram,
	})
	if result == nil || result.Accepted || result.StatusCode != http.StatusBadGateway {
		t.Fatalf("result = %+v, want refused HTTP 502", result)
	}
	if err == nil || !strings.Contains(err.Error(), "delivery was not accepted (HTTP 502): telegram handoff failed") {
		t.Fatalf("error = %v, want clear Telegram handoff failure", err)
	}
}

func TestSend_Validation(t *testing.T) {
	c := NewClient(Config{BaseURL: "https://example.com", Token: "t"})
	cases := []struct {
		name string
		n    Notification
	}{
		{"missing title", Notification{Body: "b"}},
		{"missing body", Notification{Title: "a"}},
		{"blank title", Notification{Title: "   ", Body: "b"}},
	}
	for _, tc := range cases {
		if _, err := c.Send(context.Background(), tc.n); err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}

	// Missing token is a clear, early error.
	noTok := NewClient(Config{BaseURL: "https://example.com"})
	if _, err := noTok.Send(context.Background(), Notification{Title: "a", Body: "b"}); err == nil {
		t.Error("expected error when token missing")
	}
}

// TestSend_RejectsUnknownChannelOrSeverity pins that a library caller cannot
// send a channel or severity outside the contract: the request never leaves
// the node.
func TestSend_RejectsUnknownChannelOrSeverity(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := NewClient(Config{BaseURL: srv.URL, Token: "t"})

	cases := []struct {
		name string
		n    Notification
		want string
	}{
		{"unknown channel", Notification{Title: "a", Body: "b", Channel: "email"}, "channel must be push or telegram"},
		{"case mismatch channel", Notification{Title: "a", Body: "b", Channel: "Telegram"}, "channel must be push or telegram"},
		{"unknown severity", Notification{Title: "a", Body: "b", Severity: "urgent"}, "severity must be info, warning, or critical"},
	}
	for _, tc := range cases {
		if _, err := c.Send(context.Background(), tc.n); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", tc.name, err, tc.want)
		}
	}
	if calls != 0 {
		t.Fatalf("backend called %d times for refused requests", calls)
	}

	// Every listed value is accepted, and empty still means backend default.
	for _, ch := range []Channel{"", ChannelPush, ChannelTelegram} {
		for _, sev := range []Severity{"", SeverityInfo, SeverityWarning, SeverityCritical} {
			if _, err := c.Send(context.Background(), Notification{Title: "a", Body: "b", Channel: ch, Severity: sev}); err != nil {
				t.Errorf("channel %q severity %q: %v", ch, sev, err)
			}
		}
	}
}
