package lanerun

import (
	"context"
	"errors"
)

// Errors a Gateway or its session may return. They are matched with errors.Is
// and map to infrastructure outcomes; their text is never recorded.
var (
	// ErrCredentialUnavailable means the lane credential could not be resolved
	// (no sealed key, no store). ErrCredentialRejected means the gateway refused it.
	ErrCredentialUnavailable = errors.New("lane credential unavailable")
	ErrCredentialRejected    = errors.New("lane credential rejected")
)

// GatewayRequest is what the runner asks the gateway side for one run.
type GatewayRequest struct {
	RunID string
	// CredentialRef is the profile's sealed-store name. It is a name, never a
	// value; resolving it is the gateway side's job.
	CredentialRef string
	Model         string
	// Wire is the registry entry's wire (harnessregistry.Wire*): it decides the
	// shape of the base URL the harness is pointed at.
	Wire string
}

// Endpoint is what the harness is pointed at: a base URL and a stand-in key.
// The stand-in key is not the lane credential; the real one never enters the
// harness's environment, argv, files or logs.
type Endpoint struct {
	BaseURL    string
	HarnessKey string
}

// GatewaySession is one run's access to the gateway. It is the seam for the
// sealed key store and loopback forwarder (#2207): that work supplies the real
// implementation, which holds the credential under a separate OS identity and
// pins the model. The runner only ever sees the Endpoint.
type GatewaySession interface {
	Endpoint() Endpoint
	// Models lists the model ids the gateway serves to this run, for the
	// preflight that runs before any harness cost.
	Models(ctx context.Context) ([]string, error)
	// Receipts returns the gateway's per-request receipts for this run.
	Receipts(ctx context.Context) ([]Receipt, error)
	// Close tears the session down. It is called on every exit path.
	Close() error
}

// Gateway opens a per-run session.
type Gateway interface {
	Open(ctx context.Context, req GatewayRequest) (GatewaySession, error)
}

// UnwiredGateway is the production gateway until the sealed key store and
// forwarder exist: every Open reports the credential as unavailable, so a run
// fails closed as a credential outcome rather than starting without one.
type UnwiredGateway struct{}

func (UnwiredGateway) Open(context.Context, GatewayRequest) (GatewaySession, error) {
	return nil, ErrCredentialUnavailable
}

// EgressState is what a host's egress lock check reports for a profile.
type EgressState int

const (
	EgressUnknown EgressState = iota
	EgressActive
	EgressInactive
)

func (s EgressState) String() string {
	switch s {
	case EgressActive:
		return "active"
	case EgressInactive:
		return "inactive"
	}
	return "unknown"
}

// EgressLock is the seam for the quarantine user's egress lock (#2208) and its
// doctor check. harnessUID is the uid the harness will actually run as, so a
// lock reported for some other user does not count. A profile marked
// private_repo refuses to start unless the lock is proven active for that uid;
// a public profile may start with the state recorded.
type EgressLock interface {
	State(ctx context.Context, p Profile, harnessUID int) (EgressState, error)
}

// IdentityCheck is the seam for the harness-versus-key-store identity rule
// (#2207): it returns an error when the harness identity could read the sealed
// store or the forwarder's state. A nil check is not "allowed": a private
// repository run is refused without one, a public run records nothing and the
// harness runs as the runner's own user.
type IdentityCheck func(ctx context.Context, p Profile) error
