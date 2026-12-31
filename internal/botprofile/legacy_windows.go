//go:build windows

package botprofile

import "os"

// checkLegacyDir refuses on Windows: the legacy shared profile belonged to the
// Linux host meeting bot, and no ownership check is built here, so the import
// fails closed rather than read or delete a dir it cannot prove private.
func checkLegacyDir(os.FileInfo) error { return ErrLegacyUnsafe }
