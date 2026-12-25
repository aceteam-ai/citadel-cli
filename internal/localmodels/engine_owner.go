package localmodels

import (
	"context"
	"time"

	psnet "github.com/shirou/gopsutil/v3/net"
)

// engineOwnsPort reports whether process pid itself listens on the loopback
// port. The port is picked before the engine binds it, so another local
// process can win it: neither an answer on the port nor a living engine
// proves who would receive the engine key. A failed lookup is not proof.
func engineOwnsPort(pid, port int) bool {
	connections, err := psnet.ConnectionsPid("tcp4", int32(pid))
	if err != nil {
		return false
	}
	for _, c := range connections {
		if c.Status == "LISTEN" && c.Laddr.IP == "127.0.0.1" && c.Laddr.Port == uint32(port) {
			return true
		}
	}
	return false
}

// waitEngineOwnsPort waits until the engine listens on port, or ctx ends.
func waitEngineOwnsPort(ctx context.Context, pid, port int) bool {
	for ctx.Err() == nil {
		if engineOwnsPort(pid, port) {
			return true
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	return false
}
