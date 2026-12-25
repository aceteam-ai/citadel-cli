package platform

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// An arm that fails, at the traffic hold or at the watcher, closes the proxy
// and ends the session.
func TestArmEffectGuardFailureEndsTheSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stall bool
	}{{"hold reaches its bound", true}, {"watcher cannot attach", false}} {
		t.Run(tc.name, func(t *testing.T) {
			m, st, _ := startSessionOnFakeCDP(t)
			t.Cleanup(func() { _ = m.StopAll() })
			stuck, release := make(chan struct{}, 1), make(chan struct{})
			t.Cleanup(func() { close(release) })
			proxy, err := browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{
				HoldWait: 200 * time.Millisecond,
				Resolve: func(context.Context, string) ([]netip.Addr, error) {
					stuck <- struct{}{}
					<-release
					return nil, errors.New("no address")
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(proxy.Close)
			addr := strings.TrimPrefix(proxy.ProxyURL(), "http://")
			m.mu.Lock()
			s := m.sessions[st.ID]
			m.mu.Unlock()
			s.mu.Lock()
			s.effectProxy = proxy
			// The watcher refuses a browser it cannot identify.
			s.proc.browserID = ""
			s.mu.Unlock()
			if tc.stall {
				c, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				if _, err := io.WriteString(c, "CONNECT public.test:443 HTTP/1.1\r\nHost: public.test:443\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				select {
				case <-stuck:
				case <-time.After(10 * time.Second):
					t.Fatal("the tunnel did not start")
				}
			}
			armed := make(chan error, 1)
			go func() {
				_, err := m.ArmEffectGuard(st.ID, "approved-grant", map[string]struct{}{"http://allowed.test": {}})
				armed <- err
			}()
			select {
			case err = <-armed:
			case <-time.After(10 * time.Second):
				t.Fatal("arming did not return")
			}
			want := errEffectWatcherUnavailable
			if tc.stall {
				want = browserurl.ErrEgressHold
			}
			if !errors.Is(err, want) {
				t.Fatalf("arm = %v, want %v", err, want)
			}
			if c, err := net.Dial("tcp", addr); err == nil {
				_ = c.Close()
				t.Fatal("the proxy is still open after a failed arm")
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				got, ok := m.SessionStatus(st.ID)
				if !ok {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the session outlived a failed arm: %+v", got)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
