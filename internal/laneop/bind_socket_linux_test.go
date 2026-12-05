//go:build linux

package laneop

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestBindSocketHoldsOneUseTicketUntilClientCloses(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("the local bind socket refuses root")
	}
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
