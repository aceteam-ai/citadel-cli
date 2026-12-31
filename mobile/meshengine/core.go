package meshengine

import (
	"context"
	"net/netip"
	"sort"
	"strings"
	"sync"

	"tailscale.com/control/controlclient"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnlocal"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/net/netmon"
	"tailscale.com/net/packet"
	"tailscale.com/net/tsdial"
	"tailscale.com/net/tstun"
	"tailscale.com/tsd"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
	"tailscale.com/types/logid"
	"tailscale.com/wgengine"
	"tailscale.com/wgengine/filter"
	"tailscale.com/wgengine/router"
	"tailscale.com/wgengine/wgcfg"
)

type core struct {
	owner  *Engine
	lb     *ipnlocal.LocalBackend
	sys    *tsd.System
	mon    *netmon.Monitor
	dialer *tsdial.Dialer
}

func newCore(e *Engine) (sessionCore, error) {
	logf := logger.Discard // credentials and core diagnostics never leave memory
	sys := tsd.NewSystem()
	mon, err := netmon.New(sys.Bus.Get(), logf)
	if err != nil {
		sys.Bus.Get().Close()
		return nil, err
	}
	sys.Set(mon)
	dialer := &tsdial.Dialer{Logf: logf}
	dialer.SetBus(sys.Bus.Get())
	sys.Set(dialer)
	r := &platformRouter{owner: e}
	eng, err := wgengine.NewUserspaceEngine(logf, wgengine.Config{
		Tun: e.tun, Router: r, NetMon: mon, Dialer: dialer,
		SetSubsystem: sys.Set, ControlKnobs: sys.ControlKnobs(),
		HealthTracker: sys.HealthTracker.Get(), Metrics: sys.UserMetricsRegistry(), EventBus: sys.Bus.Get(),
	})
	if err != nil {
		dialer.Close()
		mon.Close()
		sys.Bus.Get().Close()
		return nil, err
	}
	// The wrapper must be the subsystem LocalBackend receives, so every peer
	// lookup and lazy WireGuard configuration intersects the immutable approvals.
	restricted := &approvedEngine{Engine: eng, policy: e.policy}
	sys.Set(restricted)
	sys.Set(new(mem.Store))
	sys.Set(r)
	sys.HealthTracker.Get().SetMetricsRegistry(sys.UserMetricsRegistry())
	t := sys.Tun.Get()
	t.PreFilterPacketInboundFromWireGuard = func(p *packet.Parsed, _ *tstun.Wrapper) filter.Response {
		if e.canForward() && e.policy.allow(p.Buffer(), false) {
			return filter.Accept
		}
		return filter.DropSilently
	}
	t.PostFilterPacketOutboundToWireGuard = func(p *packet.Parsed, _ *tstun.Wrapper) filter.Response {
		if e.canForward() && e.policy.allow(p.Buffer(), true) {
			return filter.Accept
		}
		return filter.DropSilently
	}
	lb, err := ipnlocal.NewLocalBackend(logf, logid.PublicID{}, sys, controlclient.LocalBackendStartKeyOSNeutral)
	if err != nil {
		eng.Close()
		dialer.Close()
		mon.Close()
		sys.Bus.Get().Close()
		return nil, err
	}
	lb.SetNotifyCallback(e.notify)
	t.Start()
	return &core{owner: e, lb: lb, sys: sys, mon: mon, dialer: dialer}, nil
}

func mobilePrefs(controlURL string) *ipn.Prefs {
	return &ipn.Prefs{ControlURL: controlURL, WantRunning: true, CorpDNS: false, RouteAll: false, ShieldsUp: true, RunSSH: false}
}

func (c *core) start(joinKey string) error {
	if err := c.lb.Start(ipn.Options{AuthKey: joinKey, UpdatePrefs: mobilePrefs(c.owner.controlURL)}); err != nil {
		return err
	}
	if c.lb.State() == ipn.NeedsLogin {
		return c.lb.StartLoginInteractive(context.Background())
	}
	return nil
}
func (c *core) close() {
	c.lb.Shutdown()
	c.dialer.Close()
	c.mon.Close()
	c.sys.Bus.Get().Close()
}

// LocalBackend may request aggregate mesh, service, subnet or exit routes. The
// platform sees only approved host routes covered by the current route set.
type platformRouter struct {
	owner *Engine
	mu    sync.Mutex
}

func (*platformRouter) Up() error { return nil }
func (r *platformRouter) Set(cfg *router.Config) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owner.mu.Lock()
	r.owner.routesReady = false
	r.owner.reachable = false
	r.owner.mu.Unlock()
	var locals, routes []string
	if cfg != nil {
		for _, a := range cfg.LocalAddrs {
			if a.IsSingleIP() && meshAddress(a.Addr()) {
				locals = append(locals, a.String())
			}
		}
		if len(locals) != 0 {
			for a := range r.owner.policy.peers {
				for _, route := range cfg.Routes {
					if route.Contains(a) {
						routes = append(routes, netip.PrefixFrom(a, a.BitLen()).String())
						break
					}
				}
			}
		}
	}
	sort.Strings(locals)
	sort.Strings(routes)
	err := r.owner.callbacks.SetRoutes(strings.Join(locals, "\n"), strings.Join(routes, "\n"))
	r.owner.mu.Lock()
	r.owner.routesReady = err == nil && len(locals) != 0 && len(routes) != 0
	r.owner.reachable = false
	r.owner.mu.Unlock()
	r.owner.emit()
	return err
}
func (r *platformRouter) Close() error { return r.Set(nil) }

// approvedEngine restricts Tailscale's lazy per-peer configuration rather than
// letting an unapproved peer enter the WireGuard device through an inbound key.
type approvedEngine struct {
	wgengine.Engine
	policy *policy
}

func (e *approvedEngine) SetPeerByIPPacketFunc(fn func(netip.Addr) (key.NodePublic, bool)) {
	e.Engine.SetPeerByIPPacketFunc(func(a netip.Addr) (key.NodePublic, bool) {
		if _, ok := e.policy.peers[a]; !ok || fn == nil {
			return key.NodePublic{}, false
		}
		return fn(a)
	})
}
func (e *approvedEngine) SetPeerConfigFunc(fn func(key.NodePublic) (wgcfg.PeerConfig, bool)) {
	e.Engine.SetPeerConfigFunc(func(k key.NodePublic) (wgcfg.PeerConfig, bool) {
		if fn == nil {
			return wgcfg.PeerConfig{}, false
		}
		cfg, ok := fn(k)
		if !ok {
			return wgcfg.PeerConfig{}, false
		}
		var hosts []netip.Prefix
		for a := range e.policy.peers {
			// A subnet advertisement must not substitute for a peer's host identity.
			host := netip.PrefixFrom(a, a.BitLen())
			for _, allowed := range cfg.AllowedIPs {
				if allowed == host {
					hosts = append(hosts, host)
					break
				}
			}
		}
		if len(hosts) == 0 {
			return wgcfg.PeerConfig{}, false
		}
		cfg.AllowedIPs = hosts
		return cfg, true
	})
}
