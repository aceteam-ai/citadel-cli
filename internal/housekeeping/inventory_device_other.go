//go:build !linux && !darwin

package housekeeping

import "os"

// Portable file metadata does not expose device identity. Inventory remains
// advisory; a future native cleanup caller must supply its own mount proof.
func sameFilesystem(_, _ os.FileInfo) bool { return true }
