//go:build linux

package laneop

import (
	"context"
	"os"
	"strconv"
	"strings"
)

// NewBoundProcessRechecker fences every attested capture and every mutation
// with the live tmux server and original harness process incarnation.
func NewBoundProcessRechecker(run Exec) func(context.Context, string, BoundIdentity) bool {
	return func(ctx context.Context, panePID string, identity BoundIdentity) bool {
		if run == nil || ctx.Err() != nil || !panePIDExpr.MatchString(panePID) ||
			!panePIDExpr.MatchString(identity.TmuxServerPID) || !panePIDExpr.MatchString(identity.HarnessPID) ||
			!processStartPattern.MatchString(identity.HarnessStart) {
			return false
		}
		root, err := strconv.Atoi(panePID)
		if err != nil {
			return false
		}
		harness, err := strconv.Atoi(identity.HarnessPID)
		if err != nil {
			return false
		}
		observed, ok := procIdentityAt(harness)
		owner, ownerOK := procOwner("/proc", harness)
		if !ok || !ownerOK || owner != uint32(os.Getuid()) || observed.start != identity.HarnessStart ||
			!stableDescendant(root, harness) {
			return false
		}
		server, err := run(ctx, nil, "display-message", "-p", "#{pid}")
		if err != nil || len(server) > 24 || strings.TrimSpace(string(server)) != identity.TmuxServerPID {
			return false
		}
		again, againOK := procIdentityAt(harness)
		return againOK && again == observed && ctx.Err() == nil
	}
}

// AttestedPlatform reports whether this build can read the process identity
// that capture, send and bind verification are fenced by.
const AttestedPlatform = true
