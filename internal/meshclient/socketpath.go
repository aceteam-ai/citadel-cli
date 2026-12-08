package meshclient

import (
	"errors"
	"fmt"
)

// MaxSocketPathBytes is the longest unix socket path a client can connect to:
// sockaddr_un.sun_path holds 108 bytes including the terminating NUL. A longer
// path still binds here (the bind goes through a short descriptor path), so
// without this check the node would log "listening" while every client got
// EINVAL.
const MaxSocketPathBytes = 107

// ErrSocketPathTooLong is returned for a socket path clients could not connect to.
var ErrSocketPathTooLong = errors.New("mesh chat client socket path is too long")

// CheckSocketPath refuses a path of 108 bytes or more.
func CheckSocketPath(path string) error {
	if len(path) > MaxSocketPathBytes {
		return fmt.Errorf("%w: %d bytes, the limit for a unix socket path is %d; set client_socket_path in mesh-chat.yaml to a shorter path", ErrSocketPathTooLong, len(path), MaxSocketPathBytes)
	}
	return nil
}
