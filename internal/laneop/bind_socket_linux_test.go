//go:build linux

package laneop

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestBindPeerUsesLivePIDFDWhenAvailable(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(bindSocketDir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	path := BindSocketPath(dir)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	pid, pidfd, err := bindPeer(server, true)
	if errors.Is(err, errPeerPIDFDUnsupported) {
		unavailable(t, "kernel has no SO_PEERPIDFD")
	}
	if err != nil || pid != os.Getpid() || pidfd < 0 {
		t.Fatalf("peer pid=%d pidfd=%d err=%v", pid, pidfd, err)
	}
	defer unix.Close(pidfd)
	if !peerAlive(pidfd, pid) {
		t.Fatal("live peer pidfd refused")
	}
	if peerAlive(-1, pid) {
		t.Fatal("a missing pidfd was treated as a live peer")
	}
}

func TestBindSocketHoldsOneUseTicketUntilClientCloses(t *testing.T) {
	if os.Getuid() == 0 {
		unavailable(t, "the local bind socket refuses root")
	}
	requirePeerPIDFD(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &BindTickets{}
	served := make(chan error, 1)
	go func() {
		served <- ServeBindTickets(ctx, dir, store, func(context.Context, int) (BindFacts, error) {
			return sampleBindFacts(), nil
		}, t.Logf)
	}()
	var reply BindSocketReply
	var conn interface{ Close() error }
	var err error
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		reply, conn, err = DialBindTicket(ctx, dir)
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if reply.Label != "lane-a" || len(reply.Ticket) != 32 {
		t.Fatalf("reply=%+v", reply)
	}
	if _, err := store.Consume(ctx, reply.Ticket, reply.Label); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if _, err := store.Consume(ctx, reply.Ticket, reply.Label); err == nil {
		t.Fatal("ticket replay accepted")
	}
	_ = conn.Close()
	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("socket did not close")
	}
}

func TestTransientAcceptClassification(t *testing.T) {
	for _, err := range []error{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM, syscall.ECONNABORTED, syscall.EINTR} {
		if !transientAccept(err) {
			t.Errorf("%v was not classified as transient", err)
		}
	}
	for _, err := range []error{syscall.EINVAL, syscall.EBADF, syscall.EPERM, nil} {
		if transientAccept(err) {
			t.Errorf("%v was classified as transient", err)
		}
	}
}

// scriptedAcceptor returns its steps in order, then blocks until ctx ends.
type scriptedAcceptor struct {
	steps []acceptStep
	ctx   context.Context
}

type acceptStep struct {
	conn *net.UnixConn
	err  error
}

func (a *scriptedAcceptor) AcceptUnix() (*net.UnixConn, error) {
	if len(a.steps) == 0 {
		<-a.ctx.Done()
		return nil, net.ErrClosed
	}
	step := a.steps[0]
	a.steps = a.steps[1:]
	return step.conn, step.err
}

func TestBindAcceptLoopLogsOncePerEMFILEStreak(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	unixConn := func(fd int, name string) *net.UnixConn {
		file := os.NewFile(uintptr(fd), name)
		defer file.Close()
		conn, err := net.FileConn(file)
		if err != nil {
			t.Fatal(err)
		}
		return conn.(*net.UnixConn)
	}
	accepted := unixConn(pair[0], "accepted")
	peer := unixConn(pair[1], "peer")
	defer peer.Close()

	emfile := &net.OpError{Op: "accept", Net: "unix", Err: os.NewSyscallError("accept4", syscall.EMFILE)}
	refused := &net.OpError{Op: "accept", Net: "unix", Err: os.NewSyscallError("accept4", syscall.EBADF)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	acceptor := &scriptedAcceptor{ctx: ctx, steps: []acceptStep{
		{err: emfile}, {err: emfile}, {err: emfile},
		{conn: accepted},
		{err: emfile}, {err: emfile},
		{err: refused},
	}}
	served := make(chan *net.UnixConn, 1)
	serve := func(conn *net.UnixConn) {
		defer conn.Close()
		served <- conn
	}
	var logged []error
	logf := func(format string, args ...any) {
		for _, arg := range args {
			if err, ok := arg.(error); ok {
				logged = append(logged, err)
			}
		}
	}
	err = serveBindListener(ctx, acceptor, make(chan struct{}, MaxBindTickets), serve, logf, time.Millisecond)
	if !errors.Is(err, ErrBindTicket) {
		t.Fatalf("non-transient accept error returned %v, want ErrBindTicket", err)
	}
	if len(logged) != 2 {
		t.Fatalf("logged %d transient accept errors, want one per streak (2): %v", len(logged), logged)
	}
	for _, err := range logged {
		if !errors.Is(err, syscall.EMFILE) {
			t.Fatalf("logged %v, want EMFILE", err)
		}
	}
	select {
	case conn := <-served:
		if conn != accepted {
			t.Fatal("served a connection other than the accepted one")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the successful accept was not served")
	}
	if len(acceptor.steps) != 0 {
		t.Fatalf("%d scripted accept steps left unused", len(acceptor.steps))
	}
}
