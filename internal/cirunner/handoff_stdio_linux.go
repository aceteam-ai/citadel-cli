//go:build linux

package cirunner

import (
	"context"
	"io"
)

// BridgeStdin proxies exactly one bounded request from the WSL helper to the
// root-owned Unix socket. Its stdout is only the corresponding response.
func BridgeStdin(ctx context.Context, in io.Reader, out io.Writer) error {
	b, err := io.ReadAll(io.LimitReader(in, maxHandoffMessage+2))
	if err != nil {
		return err
	}
	resp := Response{OK: false, Error: "malformed request"}
	if len(b) > 0 && len(b) <= maxHandoffMessage+1 && b[len(b)-1] == '\n' {
		line := b[:len(b)-1]
		if req, decodeErr := decodeRequest(line); decodeErr == nil {
			if reply, callErr := CallFromUID(ctx, WSLHandoffSocket, 0, req); callErr == nil {
				resp = reply
			} else {
				resp = Response{OK: false, Error: "supervisor unreachable"}
			}
		}
	}
	encoded, err := encodeResponse(resp)
	if err != nil {
		return err
	}
	if len(encoded) > maxHandoffMessage {
		return io.ErrShortBuffer
	}
	line := append(encoded, '\n')
	n, err := out.Write(line)
	if err == nil && n != len(line) {
		return io.ErrShortWrite
	}
	return err
}
