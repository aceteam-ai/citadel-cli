// Package stopsignal lets a stop request that does not arrive as an OS signal
// reach the same shutdown path SIGINT and SIGTERM take.
//
// On Windows a service is stopped by the Service Control Manager through a
// control request, not a signal, and Go cannot raise SIGTERM into its own
// signal.Notify channels. Code that waits for shutdown calls Notify instead of
// signal.Notify; the SCM handler calls Raise, and every registered channel
// receives SIGTERM exactly as if the process had been signalled.
package stopsignal

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
)

var (
	mu        sync.Mutex
	listeners []chan<- os.Signal
)

// Notify relays SIGINT and SIGTERM to c, like
// signal.Notify(c, syscall.SIGINT, syscall.SIGTERM), and also registers c for
// Raise. As with signal.Notify, c should be buffered: a send that would block
// is dropped.
func Notify(c chan<- os.Signal) {
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
	mu.Lock()
	listeners = append(listeners, c)
	mu.Unlock()
}

// Stop undoes Notify for c.
func Stop(c chan<- os.Signal) {
	signal.Stop(c)
	mu.Lock()
	defer mu.Unlock()
	for i, l := range listeners {
		if l == c {
			listeners = append(listeners[:i], listeners[i+1:]...)
			return
		}
	}
}

// Raise delivers SIGTERM to every channel registered with Notify, without
// blocking. It returns how many channels accepted it.
func Raise() int {
	mu.Lock()
	ls := append([]chan<- os.Signal(nil), listeners...)
	mu.Unlock()
	n := 0
	for _, c := range ls {
		select {
		case c <- syscall.SIGTERM:
			n++
		default:
		}
	}
	return n
}
