//go:build windows

package serve

import "os"

// Windows has no inode to key rotation on and no owner-only unix socket
// boundary for the status API, so the stream host refuses to start there.
const platformSupported = false

func fileInode(os.FileInfo) (uint64, bool) { return 0, false }
