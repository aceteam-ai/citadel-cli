package cmd

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/deskstream"
	"github.com/aceteam-ai/citadel-cli/internal/gateway"
)

type fakeH264Server struct {
	cfg      deskstream.Config
	startErr error
	stopped  atomic.Bool
}

func (f *fakeH264Server) Start() error { return f.startErr }
func (f *fakeH264Server) Stop()        { f.stopped.Store(true) }
func (f *fakeH264Server) Port() int    { return f.cfg.Port }

type recordingUpstreams struct{ routes map[string]*gateway.Upstream }

func (r *recordingUpstreams) AddUpstream(prefix string, up *gateway.Upstream) {
	if r.routes == nil {
		r.routes = map[string]*gateway.Upstream{}
	}
	r.routes[prefix] = up
}

func withFakeH264Server(t *testing.T, startErr error) *fakeH264Server {
	t.Helper()
	fake := &fakeH264Server{startErr: startErr}
	prev := newGatewayH264Server
	newGatewayH264Server = func(cfg deskstream.Config) gatewayH264Server {
		fake.cfg = cfg
		return fake
	}
	t.Cleanup(func() { newGatewayH264Server = prev })
	return fake
}

// TestStartGatewayH264RoutesLoopbackServer pins citadel-cli#501: work mode
// serves H.264 through the gateway route to a loopback, gateway-only server,
// never a raw mesh listener, and stops it when the worker stops.
func TestStartGatewayH264RoutesLoopbackServer(t *testing.T) {
	fake := withFakeH264Server(t, nil)
	gw := &recordingUpstreams{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := startGatewayH264(ctx, gw, 5910); err != nil {
		t.Fatalf("startGatewayH264: %v", err)
	}
	if fake.cfg.Host != "127.0.0.1" || !fake.cfg.GatewayOnly {
		t.Fatalf("server config = %+v, want loopback and GatewayOnly", fake.cfg)
	}
	up := gw.routes[deskstream.StreamPath]
	if up == nil {
		t.Fatalf("no %s route registered; routes = %v", deskstream.StreamPath, gw.routes)
	}
	if up.Address != "127.0.0.1:5910" || !up.WebSocket || up.StripPrefix {
		t.Fatalf("route = %+v, want ws to 127.0.0.1:5910 with the path kept", up)
	}

	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for !fake.stopped.Load() {
		if time.Now().After(deadline) {
			t.Fatal("server not stopped after the worker context ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStartGatewayH264NoRouteWhenServerCannotStart covers a node without
// ffmpeg or X: no route, so the gateway never proxies to a dead port.
func TestStartGatewayH264NoRouteWhenServerCannotStart(t *testing.T) {
	withFakeH264Server(t, errors.New("H.264 unavailable"))
	gw := &recordingUpstreams{}
	if err := startGatewayH264(context.Background(), gw, 5910); err == nil {
		t.Fatal("want the start error returned")
	}
	if len(gw.routes) != 0 {
		t.Fatalf("routes = %v, want none", gw.routes)
	}
}
