package lanesession

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrNotProvisioned means no lane credential is available for the lane. The
// lane does not start; nothing else is tried in its place.
var ErrNotProvisioned = errors.New("lane credential not provisioned")

// Bearer is a lane-scoped credential. It prints as a placeholder however it is
// formatted or encoded; only Reveal returns the secret, and only the HTTP
// client calls it, to set the Authorization header.
type Bearer struct{ v string }

// NewBearer wraps a credential value.
func NewBearer(v string) Bearer { return Bearer{v: v} }

// Reveal returns the secret.
func (b Bearer) Reveal() string { return b.v }

// String implements fmt.Stringer.
func (Bearer) String() string { return "[redacted lane credential]" }

// GoString implements fmt.GoStringer.
func (Bearer) GoString() string { return "lanesession.Bearer{[redacted]}" }

// Format implements fmt.Formatter so no verb prints the secret.
func (b Bearer) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(b.String())) }

// MarshalText and MarshalJSON keep the secret out of encoded output.
func (b Bearer) MarshalText() ([]byte, error) { return []byte(b.String()), nil }

// MarshalJSON implements json.Marshaler.
func (b Bearer) MarshalJSON() ([]byte, error) { return []byte(`"` + b.String() + `"`), nil }

// maxBearerBytes bounds a credential.
const maxBearerBytes = 4096

// Valid reports whether the value can be put in an Authorization header safely.
func (b Bearer) Valid() bool {
	if b.v == "" || len(b.v) > maxBearerBytes {
		return false
	}
	for i := 0; i < len(b.v); i++ {
		if c := b.v[i]; c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

// CredentialProvider returns the bearer for one lane session name. It is asked
// for each request, so a rotated credential is picked up. An error means the
// lane has no credential; callers must not look elsewhere.
type CredentialProvider interface {
	Bearer(ctx context.Context, lane string) (Bearer, error)
}

// NotProvisioned is the production provider until the node's sealed lane
// credential store exists: it never supplies a bearer.
type NotProvisioned struct{}

// Bearer implements CredentialProvider.
func (NotProvisioned) Bearer(context.Context, string) (Bearer, error) {
	return Bearer{}, ErrNotProvisioned
}

var laneNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidLaneName reports whether name is a valid session name.
func ValidLaneName(name string) bool { return laneNameRE.MatchString(name) }

// ErrBadLaneName is returned for a session name the platform would not accept.
var ErrBadLaneName = errors.New("invalid lane session name")

func checkLane(name string) error {
	if !ValidLaneName(name) {
		return ErrBadLaneName
	}
	return nil
}

// CheckCredential asks the provider for the lane's bearer and checks it is
// usable, without making any request. Callers run it before anything else.
func CheckCredential(ctx context.Context, p CredentialProvider, lane string) error {
	if err := checkLane(lane); err != nil {
		return err
	}
	if p == nil {
		return ErrNotProvisioned
	}
	b, err := p.Bearer(ctx, lane)
	if err != nil {
		if errors.Is(err, ErrNotProvisioned) {
			return ErrNotProvisioned
		}
		return fmt.Errorf("%w: the credential provider failed", ErrNotProvisioned)
	}
	if !b.Valid() || strings.ContainsAny(b.Reveal(), "\r\n") {
		return fmt.Errorf("%w: the credential is not usable", ErrNotProvisioned)
	}
	return nil
}
