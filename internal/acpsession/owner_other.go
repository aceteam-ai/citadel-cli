//go:build !unix

package acpsession

import "os"

// ownedByCurrentUser cannot be decided without numeric ids; the supervisor
// does not run on these platforms (NewStarter refuses), so this is never the
// only guard.
func ownedByCurrentUser(os.FileInfo) bool { return true }

func ownerUID(os.FileInfo) (int, bool) { return 0, false }

func groupGID(os.FileInfo) (int, bool) { return 0, false }

func openDirNoFollow(path string) (*os.File, error) { return os.Open(path) }
