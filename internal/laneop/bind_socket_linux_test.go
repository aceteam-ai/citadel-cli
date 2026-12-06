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
		})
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
