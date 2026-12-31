//go:build windows

package localipc

import (
	"bufio"
	"context"
	"errors"
	"testing"
	"time"
)

func TestPipeListenDialRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Dial(ctx, ""); !errors.Is(err, ErrNotServing) {
		t.Skipf("a citadel local serve already runs for this account (%v)", err)
	}
	ln, err := Listen("")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()
	if _, err := Listen(""); err == nil {
		t.Fatal("a second Listen must fail: the first instance owns the name")
	}
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		line, _ := bufio.NewReader(c).ReadString('\n')
		_, _ = c.Write([]byte("echo " + line))
	}()
	c, err := Dial(ctx, "")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("hi\n")); err != nil {
		t.Fatal(err)
	}
	got, _ := bufio.NewReader(c).ReadString('\n')
	if got != "echo hi\n" {
		t.Fatalf("got %q", got)
	}
}
