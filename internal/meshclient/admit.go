package meshclient

import (
	"context"
	"net"
	"net/http"
	"os"
)

// Admit reports whether a local user may use the client socket. It is the whole
// admission decision: a pure function of the kernel-reported peer uid and the
// operator's explicit allowlist. An empty allowlist admits nobody, and the node's
// own uid is not special.
func Admit(uid uint32, allowed []uint32) bool {
	for _, a := range allowed {
		if a == uid {
			return true
		}
	}
	return false
}

// SocketModes returns the directory and socket modes for an allowlist. When the
// only admitted user is the one running the node, the socket is owner-only
// (0700/0600). When another user is admitted the socket must be connectable by
// them (0711/0666: others can traverse the directory but not list it); the uid
// check, not these bits, is then the boundary, and a connection from any
// unlisted user is closed before a byte is read.
func SocketModes(allowed []uint32, ownerUID uint32) (dir, sock os.FileMode) {
	if len(allowed) > 0 {
		ownerOnly := true
		for _, a := range allowed {
			if a != ownerUID {
				ownerOnly = false
			}
		}
		if ownerOnly {
			return 0o700, 0o600
		}
	}
	return 0o711, 0o666
}

// NewHTTPClient returns a client that talks to the socket at path, for the
// caller side (`citadel mesh chat --local`). It sets no overall timeout so a
// stream is not cut off; bound a request with its context.
func NewHTTPClient(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		DisableKeepAlives: true,
	}}
}

// BaseURL is the URL prefix to use with NewHTTPClient; the host is ignored.
const BaseURL = "http://citadel-mesh-chat"
