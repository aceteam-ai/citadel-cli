package meshclient

import (
	"net"
	"net/http"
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
	// Logf receives lifecycle events and refusal counts, never request content.
	Logf func(format string, args ...any)
	// Ready, when set, is called with the bound address once listening.
	Ready func(net.Addr)
}
