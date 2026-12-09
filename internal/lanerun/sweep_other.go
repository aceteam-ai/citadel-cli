//go:build !linux

package lanerun

import "errors"

// currentProcessOwner is unavailable off Linux, where no per-run directory is
// ever created (Run refuses before that point).
func currentProcessOwner() (runOwner, error) {
	return runOwner{}, errors.New("lane runs need Linux")
}

// ownerGone cannot prove a process gone without a process table, so a stale
// directory is kept rather than removed on a guess.
func ownerGone(runOwner) bool { return false }
