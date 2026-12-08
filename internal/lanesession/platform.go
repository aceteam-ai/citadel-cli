package lanesession

import (
	"context"
	"errors"
)

// Platform is the lane's view of the platform's session tools.
type Platform interface {
	// Register creates or refreshes the lane's session lease. It never takes
	// over a lease held elsewhere.
	Register(ctx context.Context, lane string) error
	// Inbox claims pending messages (at most one is asked for). A claimed
	// message is not delivered again, so every returned message must be handled.
	Inbox(ctx context.Context, lane string) (Inbox, error)
	// Heartbeat reports the lane's state.
	Heartbeat(ctx context.Context, lane string, hb Heartbeat) error
	// AppendEvents streams events into the observe feed of a control-plane
	// session (a UUID the platform issued; it is not the lane name).
	AppendEvents(ctx context.Context, lane, sessionID string, events []map[string]any) error
	// Send sends one message from the lane. It is never retried: an uncertain
	// outcome is reported, not replayed.
	Send(ctx context.Context, lane string, m Outgoing) error
}

// InboxMessage is one claimed message.
type InboxMessage struct {
	ID      string
	From    string // sender's session name
	FromRef string // collision-proof reference, preferred as the reply target
	Body    string
}

// Inbox is the result of one inbox read.
type Inbox struct {
	Messages []InboxMessage
	// Supervised means the platform keeps this lane's messages for a channel
	// bridge; this lane cannot claim them.
	Supervised bool
}

// Heartbeat is a lane state report. Reason is the closed block reason when
// State is blocked.
type Heartbeat struct {
	State  string // "busy", "idle" or "blocked"
	Reason string
}

// Outgoing is one message to send.
type Outgoing struct {
	To      string
	Body    string
	ReplyTo string
}

// ErrorKind is the closed set of failure kinds a Platform call reports.
type ErrorKind string

// Error kinds.
const (
	// KindUnauthorized: the credential was refused or lacks the scope.
	KindUnauthorized ErrorKind = "unauthorized"
	// KindTransient: network failure, timeout, 429 or 5xx; retrying later may work.
	KindTransient ErrorKind = "transient"
	// KindRejected: the platform answered but refused the call (a tool error,
	// for example an expired lease).
	KindRejected ErrorKind = "rejected"
	// KindProtocol: the answer was not what the protocol allows (malformed,
	// oversized, unexpected shape).
	KindProtocol ErrorKind = "protocol"
	// KindInvalid: the request was refused before it was sent.
	KindInvalid ErrorKind = "invalid_request"
)

// Error is a platform failure. It carries no response body and no credential.
type Error struct {
	Kind ErrorKind
	Op   string
}

func (e *Error) Error() string { return "platform " + e.Op + " failed: " + string(e.Kind) }

func newErr(kind ErrorKind, op string) error { return &Error{Kind: kind, Op: op} }

// KindOf returns the kind of a platform error, or "" for any other error.
func KindOf(err error) ErrorKind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}
