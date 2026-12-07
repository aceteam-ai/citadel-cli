package meshclient

import (
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"
)

// LoopbackConfig configures ServeLoopback: one per-lane HTTP endpoint on
// 127.0.0.1, for callers that cannot use the unix socket. The same forwarding
// Handler serves it; only admission differs.
type LoopbackConfig struct {
	// Addr must be 127.0.0.1:<port>. Any other host is refused. Port 0 picks a
	// free port (tests); node config always names one.
	Addr string
	// AllowedUIDs is this lane's allowlist. Empty refuses to serve.
	AllowedUIDs []uint32
	// Table is the kernel socket table used to find who owns the connecting
	// socket. Nil means the real /proc/net tables.
	Table SocketTable
	// Handler is normally NewPinnedHandler around the shared forwarding Handler.
	Handler http.Handler
	// MaxInFlight is this lane's own concurrent-request cap (default
	// DefaultMaxInFlight) and BodyReadTimeout how long a client may take to send
	// its body (default DefaultBodyReadTimeout).
	MaxInFlight     int
	BodyReadTimeout time.Duration
	// Logf receives lifecycle events and refusal counts, never request content.
	Logf func(format string, args ...any)
	// Ready, when set, is called with the bound address once listening on every
	// loopback address this lane takes (127.0.0.1, plus [::1] when the host has it).
	Ready func(net.Addr)
}

// PortHeldError means the lane port is already bound by another socket, so this
// lane is not served and clients of that port would reach whoever holds it.
type PortHeldError struct {
	Port int
	// UIDs are the owners of the LISTEN rows found for the port (empty when the
	// table could not say).
	UIDs []uint32
}

func (e *PortHeldError) Error() string {
	if len(e.UIDs) == 0 {
		return fmt.Sprintf("mesh chat HTTP endpoint: port %d is already in use by another socket, so this lane is NOT served; whatever holds it receives that lane's requests", e.Port)
	}
	return fmt.Sprintf("mesh chat HTTP endpoint: port %d is already held by user id(s) %v, so this lane is NOT served; whatever holds it receives that lane's requests", e.Port, e.UIDs)
}

func (e *PortHeldError) Unwrap() error { return syscall.EADDRINUSE }

// RefusalLine is the log line for a lane port that is held by someone else. Both
// address families use it, so a log search for REFUSED finds either: a lane that
// cannot take its IPv6 port is as much a refusal as one that cannot take IPv4.
func (e *PortHeldError) RefusalLine(ipv6 bool) string {
	if !ipv6 {
		return fmt.Sprintf("mesh chat client HTTP endpoint REFUSED on port %d: %v; `citadel doctor` shows the holder", e.Port, e)
	}
	holder := "another socket"
	if len(e.UIDs) > 0 {
		holder = fmt.Sprintf("user id(s) %v", e.UIDs)
	}
	return fmt.Sprintf("mesh chat client HTTP endpoint REFUSED on port %d (IPv6 loopback): [::1]:%d is already held by %s, so the lane does not hold ::1 (it still serves 127.0.0.1; a client that resolves localhost to ::1 would reach the holder); `citadel doctor` shows the holder", e.Port, e.Port, holder)
}
