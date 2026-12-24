//go:build windows

package network

import (
	"context"
	"net"

	"github.com/tailscale/go-winio"
	"golang.org/x/sys/windows"
)

// This is the Windows primitive safesocket uses, without safesocket's
// just-started-process retry loop. A truly missing pipe stays distinguishable
// from a busy or access-denied live pipe.
func dialLocalControlRaw(ctx context.Context, path string) (net.Conn, error) {
	return winio.DialPipeAccessImpLevel(ctx, path, windows.GENERIC_READ|windows.GENERIC_WRITE, winio.PipeImpLevelIdentification)
}

// The regular safesocket pipe has a Builtin Users RW ACE. Session stop is a
// privileged local operation, so its instance at the SAME pipe name uses
// sessionPipeSDDL: SYSTEM and Administrators only (admin-only attach, #1121).
func listenSessionControlEndpoint(path string) (net.Listener, error) {
	return winio.ListenPipe(path, &winio.PipeConfig{
		SecurityDescriptor: sessionPipeSDDL,
		InputBufferSize:    256 * 1024,
		OutputBufferSize:   256 * 1024,
	})
}
