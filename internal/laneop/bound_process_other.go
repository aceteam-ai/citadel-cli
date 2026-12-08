//go:build !linux

package laneop

import "context"

func NewBoundProcessRechecker(Exec) func(context.Context, string, BoundIdentity) bool {
	return func(context.Context, string, BoundIdentity) bool { return false }
}

// AttestedPlatform is false off Linux: every lane operation refuses there.
const AttestedPlatform = false
