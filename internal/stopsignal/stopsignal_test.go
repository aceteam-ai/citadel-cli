package stopsignal

import (
	"os"
	"syscall"
	"testing"
)

func TestRaiseReachesEveryListener(t *testing.T) {
	a := make(chan os.Signal, 1)
	b := make(chan os.Signal, 1)
	Notify(a)
	Notify(b)
	t.Cleanup(func() { Stop(a); Stop(b) })

	if n := Raise(); n != 2 {
		t.Fatalf("Raise delivered to %d listeners, want 2", n)
	}
	for _, c := range []chan os.Signal{a, b} {
		if got := <-c; got != syscall.SIGTERM {
			t.Fatalf("got %v, want SIGTERM", got)
		}
	}
}

func TestRaiseNeverBlocksOnAFullChannel(t *testing.T) {
	c := make(chan os.Signal, 1)
	Notify(c)
	t.Cleanup(func() { Stop(c) })
	c <- syscall.SIGINT
	if n := Raise(); n != 0 {
		t.Fatalf("Raise delivered to a full channel (%d)", n)
	}
}

func TestStopUnregisters(t *testing.T) {
	c := make(chan os.Signal, 1)
	Notify(c)
	Stop(c)
	if n := Raise(); n != 0 {
		t.Fatalf("Raise reached a stopped channel (%d)", n)
	}
}
