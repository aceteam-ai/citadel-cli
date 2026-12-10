package lanerun

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
	"github.com/aceteam-ai/citadel-cli/internal/lanegateway"
)

// ForwarderGateway is the real Gateway (citadel-cli#2207). Each Open reads the
// lane key from the sealed store, starts a per-run forwarder that holds it, and
// hands the harness only the forwarder's address and a per-run stand-in key.
// The forwarder binds loopback; a lane container passes its per-run bridge
// gateway address through lanegateway.Config.Listen. Close tears the forwarder
// down and zeroes the key.
//
// It refuses to read the key unless Identity passes: the check belongs to the
// gateway itself, not only to Deps.Identity, so a real key is never loaded for a
// run (public or private) on a host where the harness could read it.
type ForwarderGateway struct {
	Keys lanegateway.KeySource
	// Upstream is the gateway origin the real key is sent to: https, or http on
	// a loopback host.
	Upstream string
	// Identity proves the harness identity is not the key holder's. Nil refuses.
	Identity func() error
	// Client sends upstream requests (tests); nil uses a default.
	Client *http.Client
}

// IdentityCheckFor adapts an identity configuration to the runner's seam. The
// harness uid it is given must be the uid the launcher will start the harness
// with, the same value Run passes to the egress check.
func IdentityCheckFor(cfg lanegateway.IdentityConfig) IdentityCheck {
	return func(context.Context, Profile) error { return lanegateway.Check(cfg) }
}

func (g ForwarderGateway) Open(ctx context.Context, req GatewayRequest) (GatewaySession, error) {
	if g.Keys == nil || g.Identity == nil {
		return nil, ErrCredentialUnavailable
	}
	if err := g.Identity(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCredentialUnavailable, err)
	}
	if req.Wire != harnessregistry.WireAnthropicMessages && req.Wire != harnessregistry.WireOpenAIChat {
		return nil, ErrCredentialUnavailable
	}
	if err := lanegateway.HardenMemory(); err != nil {
		return nil, ErrCredentialUnavailable
	}
	key, err := g.Keys.LaneKey(req.CredentialRef)
	if err != nil {
		return nil, ErrCredentialUnavailable
	}
	defer func() {
		for i := range key {
			key[i] = 0
		}
	}()
	f, err := lanegateway.Start(lanegateway.Config{
		RunID: req.RunID, Model: req.Model, Upstream: g.Upstream, Key: key, Client: g.Client,
	})
	if err != nil {
		return nil, errors.New("lane forwarder could not start")
	}
	base := "http://" + f.Addr()
	if req.Wire == harnessregistry.WireOpenAIChat {
		base += "/v1"
	}
	return &forwarderSession{f: f, ep: Endpoint{BaseURL: base, HarnessKey: f.Credential()}}, nil
}

type forwarderSession struct {
	f  *lanegateway.Forwarder
	ep Endpoint
}

func (s *forwarderSession) Endpoint() Endpoint { return s.ep }

func (s *forwarderSession) Models(ctx context.Context) ([]string, error) {
	m, err := s.f.Models(ctx)
	if errors.Is(err, lanegateway.ErrUpstreamRejected) {
		return nil, ErrCredentialRejected
	}
	return m, err
}

func (s *forwarderSession) Receipts(context.Context) ([]Receipt, error) {
	rs := s.f.Receipts()
	out := make([]Receipt, len(rs))
	for i, r := range rs {
		out[i] = Receipt{TraceID: r.TraceID, Model: r.Model, Status: r.Status}
	}
	return out, nil
}

func (s *forwarderSession) Close() error { return s.f.Close() }
