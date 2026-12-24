package effectguard

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func heldFacts() RequestFacts {
	return RequestFacts{Method: "POST", URL: "https://example.com/private?token=secret", ResourceType: "XHR", HasBody: true, TopLevelKnown: true}
}

func TestHeldViewerPreviewStaysOutOfStatusAndExpiresWithRequest(t *testing.T) {
	table, err := NewHeldTable("session")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	facts := heldFacts()
	facts.ContentType = "application/x-www-form-urlencoded"
	p := PausedRequest{SessionID: "cdp-session", RequestID: "request"}
	held, err := table.Hold(p, facts, []byte("account=private-value&csrf=another-secret"), 3, now, false)
	if err != nil {
		t.Fatal(err)
	}
	status, _ := json.Marshal(table.List(now))
	if strings.Contains(string(status), "account") || strings.Contains(string(status), "csrf") || strings.Contains(string(status), "private") {
		t.Fatalf("status contains viewer preview: %s", status)
	}
	if got := table.ViewerList(now, 4); len(got) != 0 {
		t.Fatalf("old generation exposed preview: %+v", got)
	}
	viewer := table.ViewerList(now, 3)
	if len(viewer) != 1 || viewer[0].EffectID != held.EffectID || len(viewer[0].FormFieldNames) != 2 {
		t.Fatalf("viewer preview = %+v", viewer)
	}
	message, _ := json.Marshal(viewer)
	if strings.Contains(string(message), "private-value") || strings.Contains(string(message), "another-secret") || strings.Contains(string(message), "/private") {
		t.Fatalf("viewer preview contains request content: %s", message)
	}
	if _, err := table.Decide(held.EffectID, 3, now); err != nil || len(table.ViewerList(now, 3)) != 0 {
		t.Fatalf("decision retained preview: %v", err)
	}
	if _, err := table.Hold(p, facts, []byte("account=private-value"), 3, now, false); err != nil {
		t.Fatal(err)
	}
	if len(table.ViewerList(now.Add(31*time.Second), 3)) != 0 || len(table.Expire(now.Add(31*time.Second))) != 1 {
		t.Fatal("expired preview remained visible")
	}
	if _, err := table.Hold(p, facts, []byte("account=private-value"), 3, now, false); err != nil {
		t.Fatal(err)
	}
	table.Drain()
	if len(table.ViewerList(now, 3)) != 0 {
		t.Fatal("drained preview remained visible")
	}
}

func TestHeldTableOneShotGenerationAndRedaction(t *testing.T) {
	table, err := NewHeldTable("session")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	p := PausedRequest{SessionID: "cdp-session", RequestID: "request"}
	h, err := table.Hold(p, heldFacts(), []byte("sensitive body"), 3, now, true)
	if err != nil {
		t.Fatal(err)
	}
	if h.EffectID == "" || h.ExpiresAt != now.Add(5*time.Minute) {
		t.Fatalf("bad held metadata: %+v", h)
	}
	if strings.Contains(h.Summary.Origin, "private") || strings.Contains(h.Summary.Origin, "secret") {
		t.Fatalf("URL leaked into summary: %+v", h.Summary)
	}
	if _, err := table.Decide(h.EffectID, 4, now); !errors.Is(err, ErrHeldUnavailable) {
		t.Fatalf("changed generation: %v", err)
	}
	if len(table.List(now)) != 1 {
		t.Fatal("changed generation discarded a paused request before it could be failed")
	}
	h, err = table.Hold(p, heldFacts(), nil, 3, now, true)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := table.Decide(h.EffectID, 3, now); err != nil || got != p {
		t.Fatalf("valid decision: %+v, %v", got, err)
	}
	if _, err := table.Decide(h.EffectID, 3, now); !errors.Is(err, ErrHeldUnavailable) {
		t.Fatalf("replayed decision: %v", err)
	}
}

func TestHeldTableExpiryCapacityAndDrain(t *testing.T) {
	table, err := NewHeldTable("session")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	for i := 0; i < MaxHeldRequests; i++ {
		p := PausedRequest{SessionID: "cdp-session", RequestID: string(rune('a' + i))}
		h, err := table.Hold(p, heldFacts(), nil, 1, now, false)
		if err != nil || h.ExpiresAt != now.Add(30*time.Second) {
			t.Fatalf("hold %d: %+v, %v", i, h, err)
		}
	}
	if _, err := table.Hold(PausedRequest{SessionID: "s", RequestID: "extra"}, heldFacts(), nil, 1, now, false); !errors.Is(err, ErrHeldCapacity) {
		t.Fatalf("capacity: %v", err)
	}
	if len(table.Expire(now.Add(30*time.Second))) != MaxHeldRequests {
		t.Fatal("expired requests were not returned for failure")
	}
	if len(table.Drain()) != 0 {
		t.Fatal("expired requests remained")
	}
	h, err := table.Hold(PausedRequest{SessionID: "s", RequestID: "new"}, heldFacts(), nil, 1, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(table.Drain()) != 1 {
		t.Fatal("shutdown did not drain request")
	}
	if _, err := table.Decide(h.EffectID, 1, now); !errors.Is(err, ErrHeldUnavailable) {
		t.Fatalf("shutdown replay: %v", err)
	}
}

func TestHeldTableRefusesUnpausedOrSafeRequest(t *testing.T) {
	table, err := NewHeldTable("session")
	if err != nil {
		t.Fatal(err)
	}
	f := RequestFacts{Method: "GET", URL: "https://example.com/", ResourceType: "Document", TopLevel: true, TopLevelKnown: true, GrantedSites: map[string]struct{}{"https://example.com": {}}}
	if _, err := table.Hold(PausedRequest{SessionID: "s", RequestID: "r"}, f, nil, 1, time.Now(), true); !errors.Is(err, ErrHeldUnavailable) {
		t.Fatalf("safe request: %v", err)
	}
	if _, err := table.Hold(PausedRequest{RequestID: "r"}, heldFacts(), nil, 1, time.Now(), true); !errors.Is(err, ErrHeldUnavailable) {
		t.Fatalf("no CDP session: %v", err)
	}
}
