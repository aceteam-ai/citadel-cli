//go:build !linux

package housekeeping

import "context"

// ObserveOpenHandles has no positive observation source on this platform.
// Unknown can never be used as cleanup authorization.
func ObserveOpenHandles(context.Context, string) State { return Unknown }
