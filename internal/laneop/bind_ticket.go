package laneop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"sync"
	"time"
)

const (
	BindTicketLifetime = 60 * time.Second
	MaxBindTickets     = 64
)

var ErrBindTicket = errors.New("binding ticket refused")
var processStartPattern = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

// BindFacts are observed by the node and never supplied by the MCP caller.
type BindFacts struct {
	Pane          string `json:"pane"`
	PanePID       string `json:"pane_pid"`
	SessionID     string `json:"session_id"`
	TmuxServerPID string `json:"tmux_server_pid"`
	HarnessType   string `json:"harness_type"`
	HarnessPID    string `json:"harness_pid"`
	HarnessStart  string `json:"harness_start"`
	Label         string `json:"label"`
}

type bindTicket struct {
	facts     BindFacts
	expiresAt time.Time
	connected func() bool
	recheck   func(context.Context) bool
}

// BindTickets holds local proof only in process memory. Consumption removes
// the ticket before any potentially slow process or tmux check.
type BindTickets struct {
	mu      sync.Mutex
	pending map[string]bindTicket
	now     func() time.Time
}

func (s *BindTickets) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *BindTickets) Issue(facts BindFacts, connected func() bool, recheck func(context.Context) bool) (string, error) {
	if !LanePattern.MatchString(facts.Label) || !PanePattern.MatchString(facts.Pane) ||
		!ValidPaneBinding(facts.PanePID, facts.SessionID) || !panePIDExpr.MatchString(facts.TmuxServerPID) ||
		!panePIDExpr.MatchString(facts.HarnessPID) || !processStartPattern.MatchString(facts.HarnessStart) ||
		(facts.HarnessType != "codex" && facts.HarnessType != "claude-code") ||
		connected == nil || recheck == nil || !connected() {
		return "", ErrBindTicket
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = make(map[string]bindTicket)
	}
	now := s.clock()
	for ticket, entry := range s.pending {
		if !now.Before(entry.expiresAt) {
			delete(s.pending, ticket)
		}
	}
	if len(s.pending) >= MaxBindTickets {
		return "", ErrBindTicket
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", ErrBindTicket
	}
	ticket := hex.EncodeToString(raw[:])
	s.pending[ticket] = bindTicket{
		facts: facts, expiresAt: now.Add(BindTicketLifetime), connected: connected, recheck: recheck,
	}
	return ticket, nil
}

func (s *BindTickets) Consume(ctx context.Context, ticket, expectedLabel string) (BindFacts, error) {
	s.mu.Lock()
	entry, ok := s.pending[ticket]
	delete(s.pending, ticket)
	s.mu.Unlock()
	if !ok || !LanePattern.MatchString(expectedLabel) || entry.facts.Label != expectedLabel ||
		!s.clock().Before(entry.expiresAt) || !entry.connected() || !entry.recheck(ctx) {
		return BindFacts{}, ErrBindTicket
	}
	return entry.facts, nil
}
