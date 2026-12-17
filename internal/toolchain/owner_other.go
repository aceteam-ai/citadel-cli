//go:build !unix

package toolchain

import "os"

// ownerUID reports no owner on platforms that do not expose one. Ensure treats
// that as a refusal, so an install never proceeds without a verified owner.
func ownerUID(os.FileInfo) (uint32, bool) { return 0, false }
