//go:build windows

package cirunner

import (
	"errors"
	"testing"
	"time"
)

func TestOwnerIdleFrom(t *testing.T) {
	ticks := func(now, last uint32) func() (uint32, uint32, error) {
		return func() (uint32, uint32, error) { return now, last, nil }
	}
	if _, err := ownerIdleFrom(0, ticks(5000, 1000)); err == nil {
		t.Fatal("session 0 must not read as idle")
	}
	if d, err := ownerIdleFrom(1, ticks(5000, 1000)); err != nil || d != 4*time.Second {
		t.Fatalf("idle = %v, %v", d, err)
	}
	// The 32-bit tick counter wrapped between the input and now.
	if d, err := ownerIdleFrom(1, ticks(500, 0xFFFFFF00)); err != nil || d != 756*time.Millisecond {
		t.Fatalf("wrapped idle = %v, %v", d, err)
	}
	if _, err := ownerIdleFrom(1, func() (uint32, uint32, error) { return 0, 0, errors.New("no input info") }); err == nil {
		t.Fatal("a failed read must be an error")
	}
	if _, err := readOwnerIdle(); err != nil {
		t.Logf("live reader (no desktop in this session is expected on a service runner): %v", err)
	}
}
