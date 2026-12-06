package laneop

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func sampleBindFacts() BindFacts {
	return BindFacts{
		Pane: "%12", PanePID: "12345", SessionID: "$7", TmuxServerPID: "800",
		HarnessType: "codex", HarnessPID: "12346", HarnessStart: "91234", Label: "lane-a",
	}
}

func TestBindTicketConsumesOnceAndRechecks(t *testing.T) {
	store := &BindTickets{}
	connected := true
	checks := 0
	ticket, err := store.Issue(sampleBindFacts(), func() bool { return connected }, func(context.Context) bool {
		checks++
		return true
	})
	if err != nil || len(ticket) != 32 {
		t.Fatalf("issue: ticket=%q error=%v", ticket, err)
	}
	facts, err := store.Consume(context.Background(), ticket, "lane-a")
	if err != nil || facts.Pane != "%12" || checks != 1 {
		t.Fatalf("consume: facts=%+v checks=%d error=%v", facts, checks, err)
	}
	if _, err := store.Consume(context.Background(), ticket, "lane-a"); !errors.Is(err, ErrBindTicket) {
		t.Fatalf("replay error=%v", err)
	}
}

func TestBindTicketRefusalsConsumeTheTicket(t *testing.T) {
	now := time.Unix(100, 0)
	store := &BindTickets{now: func() time.Time { return now }}
	connected := true
	recheck := func(context.Context) bool { return true }
	issue := func() string {
		t.Helper()
		ticket, err := store.Issue(sampleBindFacts(), func() bool { return connected }, recheck)
		if err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	ticket := issue()
	if _, err := store.Consume(context.Background(), ticket, "lane-b"); !errors.Is(err, ErrBindTicket) {
		t.Fatalf("label mismatch error=%v", err)
	}
	if _, err := store.Consume(context.Background(), ticket, "lane-a"); !errors.Is(err, ErrBindTicket) {
		t.Fatalf("replay after mismatch error=%v", err)
	}
	ticket = issue()
	connected = false
	if _, err := store.Consume(context.Background(), ticket, "lane-a"); !errors.Is(err, ErrBindTicket) {
		t.Fatalf("disconnected peer error=%v", err)
	}
	connected = true
	ticket = issue()
	now = now.Add(BindTicketLifetime)
	if _, err := store.Consume(context.Background(), ticket, "lane-a"); !errors.Is(err, ErrBindTicket) {
		t.Fatalf("expired ticket error=%v", err)
	}
}

func TestBindTicketExpiryReleasesOnce(t *testing.T) {
	now := time.Unix(100, 0)
	store := &BindTickets{now: func() time.Time { return now }}
	var released atomic.Int32
	issue := func() string {
		t.Helper()
		ticket, err := store.IssueWithRelease(sampleBindFacts(), func() bool { return true }, func(context.Context) bool { return true },
			func() { released.Add(1) })
		if err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	expired := issue()
	now = now.Add(BindTicketLifetime)
	live := issue() // the sweep must release the expired ticket exactly once
	if released.Load() != 1 {
		t.Fatalf("expiry released %d times, want 1", released.Load())
	}
	if _, err := store.Consume(context.Background(), expired, "lane-a"); !errors.Is(err, ErrBindTicket) {
		t.Fatalf("swept ticket error=%v", err)
	}
	if released.Load() != 1 {
		t.Fatalf("swept ticket released again: %d", released.Load())
	}
	if _, err := store.Consume(context.Background(), live, "lane-a"); err != nil {
		t.Fatalf("live ticket error=%v", err)
	}
	if released.Load() != 2 {
		t.Fatalf("live ticket released %d times, want 2 total", released.Load())
	}
}

func TestBindTicketCapacityIsBounded(t *testing.T) {
	store := &BindTickets{}
	for range MaxBindTickets {
		if _, err := store.Issue(sampleBindFacts(), func() bool { return true }, func(context.Context) bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Issue(sampleBindFacts(), func() bool { return true }, func(context.Context) bool { return true }); !errors.Is(err, ErrBindTicket) {
		t.Fatalf("full store error=%v", err)
	}
}
