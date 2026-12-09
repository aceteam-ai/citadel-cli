package acpsession

import (
	"fmt"

	"github.com/aceteam-ai/citadel-cli/internal/acpclient"
)

// ToolKinds is the closed set of ACP tool kinds a policy can name.
var ToolKinds = []string{"read", "edit", "delete", "move", "search", "execute", "think", "fetch", "switch_mode", "other"}

// PermissionPolicy decides one session/request_permission. It sees the tool
// kind, never free text, and returns true to allow.
type PermissionPolicy interface {
	Allow(req acpclient.PermissionRequest) bool
}

// DenyAll refuses every request. It is the default.
type DenyAll struct{}

// Allow implements PermissionPolicy.
func (DenyAll) Allow(acpclient.PermissionRequest) bool { return false }

// KindPolicy allows a request only when its tool kind is one of the named
// kinds. An unknown or empty kind is always refused, whatever is named.
type KindPolicy struct{ allowed map[string]bool }

// NewKindPolicy builds a policy from names in ToolKinds; any other name is an
// error.
func NewKindPolicy(kinds ...string) (KindPolicy, error) {
	known := map[string]bool{}
	for _, k := range ToolKinds {
		known[k] = true
	}
	p := KindPolicy{allowed: map[string]bool{}}
	for _, k := range kinds {
		if !known[k] {
			return KindPolicy{}, fmt.Errorf("%q is not an ACP tool kind", k)
		}
		p.allowed[k] = true
	}
	return p, nil
}

// Allow implements PermissionPolicy.
func (p KindPolicy) Allow(req acpclient.PermissionRequest) bool {
	return p.allowed[req.ToolCall.Kind]
}

// decide turns an allow/deny decision into the response to send, from the
// options the agent actually offered. Allow picks an allow_once option only (a
// remembered "always" grant is never given); deny picks reject_once, then
// reject_always. With nothing suitable offered the answer is cancelled.
func decide(allow bool, opts []acpclient.PermissionOption) (acpclient.PermissionResponse, string) {
	pick := func(kinds ...string) (string, bool) {
		for _, k := range kinds {
			for _, o := range opts {
				if o.Kind == k {
					return o.OptionID, true
				}
			}
		}
		return "", false
	}
	if allow {
		if id, ok := pick(acpclient.OptionAllowOnce); ok {
			return acpclient.Selected(id), "allowed"
		}
	}
	if id, ok := pick(acpclient.OptionRejectOnce, acpclient.OptionRejectAlways); ok {
		return acpclient.Selected(id), "refused"
	}
	return acpclient.Cancelled(), "cancelled"
}
