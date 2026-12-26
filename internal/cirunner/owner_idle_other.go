//go:build !windows

package cirunner

import "time"

// OwnerIdleReader returns nil: CI slots on these systems run on dedicated
// nodes with no desktop input reader, so the owner_active guard is inert.
func OwnerIdleReader() func() (time.Duration, error) { return nil }
