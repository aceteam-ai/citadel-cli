package demo

import "testing"

func TestDemoServerListenAddr(t *testing.T) {
	s := NewServer(7777, "test", nil)
	if got := s.listenAddr(); got != "127.0.0.1:7777" {
		t.Fatalf("demo listen address = %q, want loopback", got)
	}
}
