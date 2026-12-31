//go:build !windows && !linux && !darwin

package localipc

import (
	"errors"
	"net"
)

// Other Unix systems have no peer credential check wired here, so the
// endpoint fails closed rather than trusting file modes alone.
func peerUID(*net.UnixConn) (int, error) {
	return 0, errors.New("peer credentials are not supported on this OS")
}
