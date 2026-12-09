//go:build !linux

package jobs

import "os"

func objectPullExistingMatches(*os.Root, string, int64, []byte) bool { return false }
func objectPullEnsureParent(*os.Root, string) error                  { return os.ErrInvalid }
func objectPullPublish(*os.Root, *os.File, string) error             { return os.ErrInvalid }
