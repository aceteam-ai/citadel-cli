//go:build !linux

package jobs

import "os"

// OBJECT_PULL is not configured without Linux anonymous staging. Keep the
// fallback defined so the package cross-compiles on other platforms.
func objectPullReserve(*os.File, int64) (bool, error) { return false, nil }
