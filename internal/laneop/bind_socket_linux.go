//go:build linux

package laneop

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const bindSocketName = "bind.sock"
const bindLockName = "bind.lock"

type BindSocketReply struct {
	Ticket string `json:"ticket"`
	Label  string `json:"label"`
}

func bindSocketDir(dir string) string { return filepath.Join(dir, "lane-bind") }

// BindSocketPath lives in a private child of the node configuration directory.
func BindSocketPath(dir string) string { return filepath.Join(bindSocketDir(dir), bindSocketName) }

func ownedPrivateDir(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Getuid()) && os.Getuid() != 0
}

func bindPeer(conn *net.UnixConn) (int, int, bool) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, -1, false
	}
	var cred *unix.Ucred
	var inspectErr error
	pidfd := -1
	if raw.Control(func(fd uintptr) {
		cred, inspectErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if inspectErr != nil || cred == nil || cred.Uid != uint32(os.Getuid()) || cred.Pid <= 0 {
			return
		}
		pidfd, inspectErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PEERPIDFD)
		if inspectErr == unix.ENOPROTOOPT || inspectErr == unix.EOPNOTSUPP || inspectErr == unix.EINVAL {
			pidfd, inspectErr = -1, nil // Older kernels retain the start-time checks.
		} else if inspectErr == nil {
			unix.CloseOnExec(pidfd)
		}
	}) != nil || inspectErr != nil || cred == nil || cred.Uid != uint32(os.Getuid()) || cred.Pid <= 0 {
		if pidfd >= 0 {
			_ = unix.Close(pidfd)
		}
		return 0, -1, false
	}
	return int(cred.Pid), pidfd, true
}

func peerPIDFDAlive(pidfd int) bool {
	return pidfd < 0 || unix.PidfdSendSignal(pidfd, 0, nil, 0) == nil
}

// ServeBindTickets only serves a peer whose process tree proves one harness
// in one tmux pane. The socket connection stays open through MCP verification.
func ServeBindTickets(ctx context.Context, dir string, store *BindTickets, prove func(context.Context, int) (BindFacts, error)) error {
	if store == nil || prove == nil {
		return ErrBindTicket
	}
	privateDir := bindSocketDir(dir)
	if err := os.Mkdir(privateDir, 0700); err != nil && !os.IsExist(err) {
		return ErrBindTicket
	}
	if !ownedPrivateDir(privateDir) {
		return ErrBindTicket
	}
	lockFD, err := unix.Open(filepath.Join(privateDir, bindLockName), unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return ErrBindTicket
	}
	defer unix.Close(lockFD)
	var lockStat unix.Stat_t
	if unix.Fstat(lockFD, &lockStat) != nil || lockStat.Mode&unix.S_IFMT != unix.S_IFREG ||
		lockStat.Mode&0777 != 0600 || lockStat.Uid != uint32(os.Getuid()) || lockStat.Nlink != 1 ||
		unix.Flock(lockFD, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return ErrBindTicket
	}
	defer unix.Flock(lockFD, unix.LOCK_UN)
	path := BindSocketPath(dir)
	if stale, statErr := os.Lstat(path); statErr == nil {
		owner, ownerOK := stale.Sys().(*syscall.Stat_t)
		if stale.Mode()&os.ModeSocket == 0 || !ownerOK || owner.Uid != uint32(os.Getuid()) || owner.Nlink != 1 || os.Remove(path) != nil {
			return ErrBindTicket
		}
	} else if !os.IsNotExist(statErr) {
		return ErrBindTicket
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return ErrBindTicket
	}
	listener.SetUnlinkOnClose(false)
	info, err := os.Lstat(path)
	if err != nil {
		_ = listener.Close()
		return ErrBindTicket
	}
	defer func() {
		_ = listener.Close()
		if current, statErr := os.Lstat(path); statErr == nil && os.SameFile(info, current) {
			_ = os.Remove(path)
		}
	}()
	if info.Mode()&os.ModeSocket == 0 || os.Chmod(path, 0600) != nil {
		return ErrBindTicket
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, current) || current.Mode().Perm() != 0600 {
		return ErrBindTicket
	}
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	seats := make(chan struct{}, MaxBindTickets)
	for {
		conn, acceptErr := listener.AcceptUnix()
		if acceptErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			return ErrBindTicket
		}
		select {
		case seats <- struct{}{}:
			go func() {
				defer func() { <-seats }()
				serveBindPeer(ctx, conn, store, prove)
			}()
		default:
			_ = conn.Close()
		}
	}
}

func serveBindPeer(ctx context.Context, conn *net.UnixConn, store *BindTickets, prove func(context.Context, int) (BindFacts, error)) {
	defer conn.Close()
	peerPID, pidfd, ok := bindPeer(conn)
	if !ok {
		return
	}
	if pidfd >= 0 {
		defer unix.Close(pidfd)
	}
	if !peerPIDFDAlive(pidfd) {
		return
	}
	peerIdentity, ok := procIdentityAt(peerPID)
	if !ok {
		return
	}
	proofCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	facts, err := prove(proofCtx, peerPID)
	cancel()
	if err != nil || !peerPIDFDAlive(pidfd) {
		return
	}
	var connected atomic.Bool
	connected.Store(true)
	ticket, err := store.Issue(facts, func() bool { return connected.Load() && peerPIDFDAlive(pidfd) }, func(ctx context.Context) bool {
		if !peerPIDFDAlive(pidfd) {
			return false
		}
		currentPeer, live := procIdentityAt(peerPID)
		if !live || currentPeer != peerIdentity {
			return false
		}
		current, proofErr := prove(ctx, peerPID)
		return proofErr == nil && current == facts && peerPIDFDAlive(pidfd)
	})
	if err != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if json.NewEncoder(conn).Encode(BindSocketReply{Ticket: ticket, Label: facts.Label}) != nil {
		connected.Store(false)
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(BindTicketLifetime))
	var one [1]byte
	_, _ = conn.Read(one[:])
	connected.Store(false)
}

// DialBindTicket keeps the local process connection alive until the caller
// closes it after the MCP result. The node ID and API URL are never read here.
func DialBindTicket(ctx context.Context, dir string) (BindSocketReply, io.Closer, error) {
	if !ownedPrivateDir(bindSocketDir(dir)) {
		return BindSocketReply{}, nil, ErrBindTicket
	}
	path := BindSocketPath(dir)
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		return BindSocketReply{}, nil, ErrBindTicket
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) {
		return BindSocketReply{}, nil, ErrBindTicket
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return BindSocketReply{}, nil, ErrBindTicket
	}
	peer, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return BindSocketReply{}, nil, ErrBindTicket
	}
	_, pidfd, ok := bindPeer(peer)
	if pidfd >= 0 {
		_ = unix.Close(pidfd)
	}
	if !ok {
		_ = conn.Close()
		return BindSocketReply{}, nil, ErrBindTicket
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var reply BindSocketReply
	if json.NewDecoder(io.LimitReader(conn, 512)).Decode(&reply) != nil ||
		!LanePattern.MatchString(reply.Label) || len(reply.Ticket) != 32 {
		_ = conn.Close()
		return BindSocketReply{}, nil, ErrBindTicket
	}
	return reply, conn, nil
}
