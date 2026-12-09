package jobs

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Fallocate reserves blocks on the anonymous inode before the HTTPS request.
// The caller truncates it to the measured download length before publication;
// closing it releases every reservation on a failed transfer.
func objectPullReserve(staging *os.File, maxBytes int64) (bool, error) {
	err := unix.Fallocate(int(staging.Fd()), 0, 0, maxBytes)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EINVAL):
		// The preflight with headroom remains the conservative fallback.
		return false, nil
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT), errors.Is(err, unix.EFBIG):
		return false, objectPullRefusal("insufficient_space")
	default:
		return false, objectPullRefusal("reservation_failed")
	}
}
