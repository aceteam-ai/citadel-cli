package cdppipe

import (
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// Supported reports whether this OS can launch a browser on a pipe.
const Supported = true

// NewPair creates the two channels of an automation pipe. child is the
// browser's side in descriptor order (3 reads commands, 4 writes answers): pass
// it as exec.Cmd.ExtraFiles and close it once the browser has started. Every
// descriptor is close-on-exec, so no other child process inherits one, and the
// channels are sockets because, unlike a FIFO, a socket cannot be reopened
// through /proc/<pid>/fd.
func NewPair() (in, out net.Conn, child []*os.File, err error) {
	defer func() {
		if err != nil {
			for _, c := range []net.Conn{in, out} {
				if c != nil {
					_ = c.Close()
				}
			}
			for _, f := range child {
				_ = f.Close()
			}
			in, out, child = nil, nil, nil
		}
	}()
	one := func() (net.Conn, error) {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return nil, fmt.Errorf("create browser automation pipe: %w", err)
		}
		child = append(child, os.NewFile(uintptr(fds[1]), "cdp-pipe"))
		parent := os.NewFile(uintptr(fds[0]), "cdp-pipe")
		defer parent.Close()
		return net.FileConn(parent)
	}
	if out, err = one(); err != nil {
		return
	}
	in, err = one()
	return
}
