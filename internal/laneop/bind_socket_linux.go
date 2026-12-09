//go:build linux

package laneop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const bindSocketName = "bind.sock"
const bindLockName = "bind.lock"

type BindSocketReply struct {
	Ticket string `json:"ticket,omitempty"`
	Label  string `json:"label,omitempty"`
	// Error is one fixed refusal code, never free text.
	Error string `json:"error,omitempty"`
}

// ErrBindPIDFDUnsupported is the refusal returned when the kernel cannot prove
// which process connected to the bind socket.
var ErrBindPIDFDUnsupported = fmt.Errorf("%w: this kernel cannot identify the connecting process (SO_PEERPIDFD, Linux 6.5 or newer); lane binding is refused", ErrBindTicket)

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

// errPeerPIDFDUnsupported means the kernel cannot hand out a pidfd for the
// socket peer. Without one a numeric PID cannot be tied to the connecting
// process, so the bind is refused rather than guessed.
var errPeerPIDFDUnsupported = errors.New("socket peer pidfd unsupported")

// replyPeerPIDFDUnsupported is the only refusal code the socket reports.
const replyPeerPIDFDUnsupported = "peer_pidfd_unsupported"

// peerPIDFDOption reads SO_PEERPIDFD. Tests replace it to model older kernels.
var peerPIDFDOption = func(fd int) (int, error) {
	return unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_PEERPIDFD)
}

// bindPeer reads the connecting process's credentials. With wantPIDFD it also
// returns a pidfd for that exact process, or errPeerPIDFDUnsupported when the
// kernel cannot provide one. Without it the returned pidfd is -1.
func bindPeer(conn *net.UnixConn, wantPIDFD bool) (int, int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, -1, ErrBindTicket
	}
	var cred *unix.Ucred
	var inspectErr error
	pidfd := -1
	if raw.Control(func(fd uintptr) {
		cred, inspectErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if inspectErr != nil || cred == nil || cred.Uid != uint32(os.Getuid()) || cred.Pid <= 0 || !wantPIDFD {
			return
		}
		pidfd, inspectErr = peerPIDFDOption(int(fd))
		if inspectErr == unix.ENOPROTOOPT || inspectErr == unix.EOPNOTSUPP || inspectErr == unix.EINVAL {
			pidfd, inspectErr = -1, errPeerPIDFDUnsupported
		} else if inspectErr == nil && pidfd < 0 {
			inspectErr = errPeerPIDFDUnsupported
		} else if inspectErr == nil {
			unix.CloseOnExec(pidfd)
		}
	}) != nil || inspectErr != nil || cred == nil || cred.Uid != uint32(os.Getuid()) || cred.Pid <= 0 {
		if pidfd >= 0 {
			_ = unix.Close(pidfd)
		}
		if errors.Is(inspectErr, errPeerPIDFDUnsupported) {
			return 0, -1, errPeerPIDFDUnsupported
		}
		return 0, -1, ErrBindTicket
	}
	return int(cred.Pid), pidfd, nil
}

// peerHold owns the peer pidfd for the life of one ticket. Closing it and
// probing it are serialized, so a probe after the close reports not-alive
// instead of signalling a descriptor number that may belong to someone else.
type peerHold struct {
	mu     sync.Mutex
	pidfd  int
	pid    int
	closed bool
	// probe replaces peerAlive when set. Production leaves it nil; tests set
	// it to prove that a closed hold never probes a descriptor number that
	// may have been reused.
	probe func(pidfd, pid int) bool
}

func (h *peerHold) alive() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	if h.probe != nil {
		return h.probe(h.pidfd, h.pid)
	}
	return peerAlive(h.pidfd, h.pid)
}

func (h *peerHold) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.closed = true
		_ = unix.Close(h.pidfd)
	}
}

// peerAlive is true only while the exact process behind the pidfd still runs.
// A missing pidfd is never treated as alive, and a zombie no longer counts.
func peerAlive(pidfd, pid int) bool {
	if pidfd < 0 || unix.PidfdSendSignal(pidfd, 0, nil, 0) != nil {
		return false
	}
	state, ok := procStateAt(pid)
	return ok && state != 'Z' && state != 'X'
}

// ServeBindTickets only serves a peer whose process tree proves one harness
// in one tmux pane. The socket connection stays open through MCP verification.
// logf receives the transient accept errors the loop survives.
func ServeBindTickets(ctx context.Context, dir string, store *BindTickets, prove func(context.Context, int) (BindFacts, error), logf func(format string, args ...any)) error {
	if store == nil || prove == nil || logf == nil {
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
	serve := func(conn *net.UnixConn) { serveBindPeer(ctx, conn, store, prove) }
	return serveBindListener(ctx, listener, seats, serve, logf, 100*time.Millisecond)
}

// bindAcceptor is the part of *net.UnixListener the accept loop uses, so a
// test can script accept errors.
type bindAcceptor interface {
	AcceptUnix() (*net.UnixConn, error)
}

// serveBindListener accepts peers until ctx ends or accept fails for a reason
// that will not clear on its own. Each accepted peer takes a seat; a peer that
// finds every seat taken is closed. A transient accept failure is logged once
// per streak and retried after retryDelay; a successful accept ends the streak.
func serveBindListener(ctx context.Context, listener bindAcceptor, seats chan struct{}, serve func(*net.UnixConn), logf func(string, ...any), retryDelay time.Duration) error {
	retrying := false
	for {
		conn, acceptErr := listener.AcceptUnix()
		if acceptErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			if transientAccept(acceptErr) {
				// Descriptor or memory pressure ends on its own; keep serving.
				// Log once per streak so a persistent condition stays visible
				// without flooding the log on every retry.
				if !retrying {
					retrying = true
					logf("lane bind: transient accept error, retrying: %v", acceptErr)
				}
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(retryDelay):
				}
				continue
			}
			return ErrBindTicket
		}
		retrying = false
		select {
		case seats <- struct{}{}:
			go func() {
				defer func() { <-seats }()
				serve(conn)
			}()
		default:
			_ = conn.Close()
		}
	}
}

func transientAccept(err error) bool {
	for _, errno := range []error{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM, syscall.ECONNABORTED, syscall.EINTR} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

func serveBindPeer(ctx context.Context, conn *net.UnixConn, store *BindTickets, prove func(context.Context, int) (BindFacts, error)) {
	defer conn.Close()
	peerPID, pidfd, err := bindPeer(conn, true)
	if err != nil {
		if errors.Is(err, errPeerPIDFDUnsupported) {
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			_ = json.NewEncoder(conn).Encode(BindSocketReply{Error: replyPeerPIDFDUnsupported})
		}
		return
	}
	hold := &peerHold{pidfd: pidfd, pid: peerPID}
	defer hold.close() // the ticket's release also closes it, once
	alive := hold.alive
	if !alive() {
		return
	}
	peerIdentity, ok := procIdentityAt(peerPID)
	if !ok {
		return
	}
	proofCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	facts, err := prove(proofCtx, peerPID)
	cancel()
	if err != nil || !alive() {
		return
	}
	var connected atomic.Bool
	connected.Store(true)
	ticket, err := store.IssueWithRelease(facts, func() bool { return connected.Load() && alive() }, func(ctx context.Context) bool {
		if !alive() {
			return false
		}
		currentPeer, live := procIdentityAt(peerPID)
		if !live || currentPeer != peerIdentity {
			return false
		}
		current, proofErr := prove(ctx, peerPID)
		return proofErr == nil && current == facts && alive()
	}, hold.close)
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
	if _, _, err := bindPeer(peer, false); err != nil {
		_ = conn.Close()
		return BindSocketReply{}, nil, ErrBindTicket
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var reply BindSocketReply
	if json.NewDecoder(io.LimitReader(conn, 512)).Decode(&reply) != nil {
		_ = conn.Close()
		return BindSocketReply{}, nil, ErrBindTicket
	}
	if reply.Error == replyPeerPIDFDUnsupported {
		_ = conn.Close()
		return BindSocketReply{}, nil, ErrBindPIDFDUnsupported
	}
	if reply.Error != "" ||
		!LanePattern.MatchString(reply.Label) || len(reply.Ticket) != 32 {
		_ = conn.Close()
		return BindSocketReply{}, nil, ErrBindTicket
	}
	return reply, conn, nil
}
