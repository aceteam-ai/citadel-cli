package demo

import (
	"context"
	"testing"
)

func TestDemoServerListenAddr(t *testing.T) {
	s := NewServer(7777, "test", nil)
	if got := s.listenAddr(); got != "127.0.0.1:7777" {
		t.Fatalf("demo listen address = %q, want loopback", got)
	}
}

func TestDemoServerStartUsesLoopback(t *testing.T) {
	s := NewServer(0, "test", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.server.Addr; got != "127.0.0.1:0" {
		t.Fatalf("Start server address = %q, want loopback", got)
	}
}
