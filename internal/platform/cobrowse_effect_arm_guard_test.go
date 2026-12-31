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
	previousProof := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return true }
	t.Cleanup(func() { externalProtocolLaunchProven = previousProof })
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
			s.effectStandby = true
			s.downloadDeny = true
			s.quietLaunch = true
			s.noExternalProtocols = true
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

func TestArmEffectGuardRequiresProvenStandbyLaunch(t *testing.T) {
	previousProof := externalProtocolLaunchProven
	externalProtocolLaunchProven = func() bool { return true }
	t.Cleanup(func() { externalProtocolLaunchProven = previousProof })
	e := newEgressEnv(t)
	m := newCobrowseSessionManager(trustedBaseDir(t), 2)
	m.SetEgressRequired(func() bool { return true })
	t.Cleanup(func() { _ = m.StopAll() })
	st, err := m.StartSessionWithEffectStandby("", nil, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if lo := e.last(); !lo.DownloadDeny || !lo.Quiet || lo.NoExternalProtocols != hostBlocksExternalProtocols {
		t.Fatalf("standby launch flags: download deny=%v quiet=%v no external protocols=%v", lo.DownloadDeny, lo.Quiet, lo.NoExternalProtocols)
	}
	externalProtocolLaunchProven = func() bool { return false }
	if _, err := m.ArmEffectGuard(st.ID, "approved-grant", map[string]struct{}{"https://example.com": {}}); !errors.Is(err, ErrExternalProtocolProofRequired) {
		t.Fatalf("unproven standby arm = %v", err)
	}
	externalProtocolLaunchProven = func() bool { return true }
	m.mu.Lock()
	s := m.sessions[st.ID]
	m.mu.Unlock()
	cases := []struct {
		name                  string
		deny, quiet, protocol bool
	}{
		{"downloads allowed", false, true, true},
		{"background networking allowed", true, false, true},
	}
	if hostBlocksExternalProtocols {
		cases = append(cases, struct {
			name                  string
			deny, quiet, protocol bool
		}{"external protocols allowed", true, true, false})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s.mu.Lock()
			s.downloadDeny, s.quietLaunch, s.noExternalProtocols = tc.deny, tc.quiet, tc.protocol
			s.mu.Unlock()
			if _, err := m.ArmEffectGuard(st.ID, "approved-grant", map[string]struct{}{"https://example.com": {}}); !errors.Is(err, ErrEffectArmUnavailable) {
				t.Fatalf("arm without launch controls = %v", err)
			}
		})
	}
	s.mu.Lock()
	s.downloadDeny, s.quietLaunch, s.noExternalProtocols = true, true, hostBlocksExternalProtocols
	s.mu.Unlock()
	public, err := m.StartSessionWithDownloadDeny("", nil, nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ArmEffectGuard(public.ID, "approved-grant", map[string]struct{}{"https://example.com": {}}); !errors.Is(err, ErrEffectArmUnavailable) {
		t.Fatalf("non-standby arm = %v", err)
	}
}
