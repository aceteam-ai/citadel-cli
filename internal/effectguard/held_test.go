package effectguard

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func heldFacts() RequestFacts {
	return RequestFacts{Method: "POST", URL: "https://example.com/private?token=secret", ResourceType: "XHR", HasBody: true, TopLevelKnown: true}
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
