//go:build !linux

package laneop

import "context"

// Pane process-tree proof is currently available only on Linux nodes.
func harnessInPaneTree(context.Context, int, string) bool { return false }
