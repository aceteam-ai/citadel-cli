//go:build !linux

package laneop

import "context"

// Other platforms do not currently provide a process-tree identity proof.
func NewHarnessVerifier() func(context.Context, int, string) bool {
	return func(context.Context, int, string) bool { return false }
}
