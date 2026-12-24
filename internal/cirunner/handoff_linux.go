//go:build linux

package cirunner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// maxHandoffMessage bounds one handoff message in either direction.
const maxHandoffMessage = 1 << 20

const handoffIOTimeout = 15 * time.Second

// HandoffServer serves the supervisor side of the handoff socket.
//
// Two independent checks admit a peer: the socket file is mode 0660 with the
// handoff group (so only the CI account and members of that group can
// connect at all), and every accepted connection's kernel-reported peer uid
// must be in AllowUIDs (the worker account, and root for local status).
type HandoffServer struct {
	Path      string
	GID       int
	AllowUIDs []int
	Handle    func(ctx context.Context, req Request) Response
	Log       func(format string, args ...any)
}

// Serve listens until ctx is done.
func (h *HandoffServer) Serve(ctx context.Context) error {
	if h.Handle == nil {
		return errors.New("handoff: no handler")
	}
	if h.Log == nil {
		h.Log = func(string, ...any) {}
	}
	if err := os.MkdirAll(filepath.Dir(h.Path), 0o750); err != nil {
		return err
	}
	if h.GID >= 0 {
		if err := os.Chown(filepath.Dir(h.Path), -1, h.GID); err != nil {
			return fmt.Errorf("handoff: set socket dir group: %w", err)
		}
		if err := os.Chmod(filepath.Dir(h.Path), 0o750); err != nil {
			return err
		}
	}
	_ = os.Remove(h.Path)
	old := unix.Umask(0o117)
	ln, err := net.Listen("unix", h.Path)
	unix.Umask(old)
	if err != nil {
		return err
	}
	defer os.Remove(h.Path)
	if h.GID >= 0 {
		if err := os.Chown(h.Path, -1, h.GID); err != nil {
			_ = ln.Close()
			return fmt.Errorf("handoff: set socket group: %w", err)
		}
	}
	if err := os.Chmod(h.Path, 0o660); err != nil {
		_ = ln.Close()
		return err
	}
	go func() { <-ctx.Done(); _ = ln.Close() }()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go h.serveConn(ctx, conn.(*net.UnixConn))
	}
}

func (h *HandoffServer) serveConn(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()
	uid, err := peerUID(conn)
	if err != nil || !h.allowed(uid) {
		h.Log("ci-runner: refused a handoff connection from uid %d", uid)
		return
	}
	_ = conn.SetDeadline(time.Now().Add(handoffIOTimeout))
	line, err := readLine(conn)
	if err != nil {
		return
	}
	req, err := decodeRequest(line)
	resp := Response{OK: false, Error: "malformed request"}
	if err == nil {
		resp = h.Handle(ctx, req)
	}
	b, err := encodeResponse(resp)
	if err != nil {
		return
	}
	_, _ = conn.Write(append(b, '\n'))
}

func (h *HandoffServer) allowed(uid int) bool {
	for _, u := range h.AllowUIDs {
		if u == uid {
			return true
		}
	}
	return false
}

func peerUID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return -1, err
	}
	var cred *unix.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return -1, err
	}
	if cerr != nil {
		return -1, cerr
	}
	return int(cred.Uid), nil
}

func readLine(conn net.Conn) ([]byte, error) {
	r := bufio.NewReaderSize(conn, 64<<10)
	var out []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
		if len(out) > maxHandoffMessage {
			return nil, errors.New("handoff message too large")
		}
		if !isPrefix {
			return out, nil
		}
	}
}

// Call sends one request to the supervisor and returns its response.
func Call(ctx context.Context, path string, req Request) (Response, error) {
	return CallFromUID(ctx, path, 0, req)
}

// CallFromUID verifies the socket server before sending a JIT secret. Only
// the root-owned supervisor may receive production handoff requests.
func CallFromUID(ctx context.Context, path string, expectedUID int, req Request) (Response, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	uid, err := peerUID(conn.(*net.UnixConn))
	if err != nil {
		return Response{}, err
	}
	if uid != expectedUID {
		return Response{}, fmt.Errorf("handoff: refused server uid %d", uid)
	}
	deadline := time.Now().Add(handoffIOTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	b, err := encodeRequest(req)
	if err != nil {
		return Response{}, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return Response{}, err
	}
	line, err := readLine(conn)
	if err != nil {
		return Response{}, err
	}
	return decodeResponse(line)
}
