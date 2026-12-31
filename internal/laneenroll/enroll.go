// Package laneenroll prepares node-local lane credentials. Issuance is injected:
// no production server endpoint is assumed until its contract is available.
package laneenroll

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

var (
	ErrContractUnavailable = errors.New("lane credential issuance is not available yet")
	ErrApprovalRequired    = errors.New("host owner approval is required for lane enrollment")
	ErrInvalidGrant        = errors.New("lane credential response refused")
	ErrCredsMissing        = errors.New("creds_missing")
	ErrStorage             = errors.New("lane credential storage unavailable")
	ErrIssue               = errors.New("lane credential issuance failed")
)

// Grant is the issuer's bounded response. Credential is never JSON encoded in
// output; the sealed store serializes it only inside its encrypted payload.
// HostApproved is only the issuer's claim, checked here: the server's own
// record of host-owner approval is the authority, never this flag.
type Grant struct {
	Credential        []byte   `json:"-"`
	NodeID            string   `json:"node_id"`
	Lane              string   `json:"lane"`
	Tools             []string `json:"tools"`
	RequestsPerMinute int      `json:"requests_per_minute"`
	AccountLabel      string   `json:"account_label"`
	HostApproved      bool     `json:"host_approved"`
}

type Issuer interface {
	Issue(context.Context, string, string) (Grant, error)
}

type Store interface {
	HostApproved() (bool, error)
	Save(string, Grant) error
	Load(string) (Grant, error)
}

// Receipt is safe for terminal output and a future heartbeat or event.
type Receipt struct {
	Lane         string    `json:"lane"`
	Present      bool      `json:"present"`
	AccountLabel string    `json:"account_label,omitempty"`
	EnrolledAt   time.Time `json:"enrolled_at"`
}

type Service struct {
	Snapshot declaredsession.Snapshot
	NodeID   string
	Issuer   Issuer
	Store    Store
	Now      func() time.Time
}

func (s Service) Enroll(ctx context.Context, lane string) (Receipt, error) {
	if declaredsession.ValidateName(lane) != nil || s.NodeID == "" || s.Store == nil {
		return Receipt{}, declaredsession.ErrConfig
	}
	d, ok := s.Snapshot.Lookup(lane)
	if !ok || !d.Enabled {
		return Receipt{}, declaredsession.ErrConfig
	}
	if s.Issuer == nil {
		return Receipt{}, ErrContractUnavailable
	}
	approved, err := s.Store.HostApproved()
	if err != nil {
		return Receipt{}, ErrStorage
	}
	if !approved {
		return Receipt{}, ErrApprovalRequired
	}
	grant, err := s.Issuer.Issue(ctx, s.NodeID, lane)
	if err != nil {
		return Receipt{}, ErrIssue
	}
	defer wipeBytes(grant.Credential)
	if !validGrant(grant, s.NodeID, lane) {
		return Receipt{}, ErrInvalidGrant
	}
	if err := s.Store.Save(lane, grant); err != nil {
		return Receipt{}, ErrStorage
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	return Receipt{Lane: lane, Present: true, AccountLabel: grant.AccountLabel, EnrolledAt: now().UTC()}, nil
}

// Preflight is an opt-in launch/move seam. Callers must not activate it until
// the server issuance contract and local handout are wired.
func (s Service) Preflight(lane string) error {
	if declaredsession.ValidateName(lane) != nil || s.NodeID == "" || s.Store == nil {
		return declaredsession.ErrConfig
	}
	grant, err := s.Store.Load(lane)
	defer wipeBytes(grant.Credential)
	if err != nil || !validGrant(grant, s.NodeID, lane) {
		return ErrCredsMissing
	}
	return nil
}

func validGrant(g Grant, nodeID, lane string) bool {
	if !g.HostApproved || g.NodeID != nodeID || g.Lane != lane || len(g.Credential) < 16 || len(g.Credential) > 4096 ||
		g.RequestsPerMinute < 1 || g.RequestsPerMinute > 1000 || len(g.AccountLabel) > 128 ||
		strings.ContainsAny(g.AccountLabel, "\r\n\x00") || strings.Contains(g.AccountLabel, string(g.Credential)) || len(g.Tools) != 2 {
		return false
	}
	seen := map[string]bool{}
	for _, tool := range g.Tools {
		if tool != "mcp" && tool != "session" || seen[tool] {
			return false
		}
		seen[tool] = true
	}
	return seen["mcp"] && seen["session"]
}

// String and Format keep the credential out of every fmt rendering of a
// Grant, including %v, %+v, %#v and %s, and a Grant nested in another value.
func (g Grant) String() string {
	return fmt.Sprintf("laneenroll.Grant{lane:%q node:%q tools:%q requests_per_minute:%d credential:[redacted]}",
		g.Lane, g.NodeID, g.Tools, g.RequestsPerMinute)
}

func (g Grant) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, g.String())
}

// wipeBytes zeroes a credential buffer once the caller is done with it.
func wipeBytes(value []byte) {
	for i := range value {
		value[i] = 0
	}
}
