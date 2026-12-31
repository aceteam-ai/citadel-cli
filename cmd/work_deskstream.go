package cmd

import (
	"context"
	"fmt"

	"github.com/aceteam-ai/citadel-cli/internal/deskstream"
	"github.com/aceteam-ai/citadel-cli/internal/gateway"
)

// gatewayH264Server is the part of deskstream.Server that work mode uses, so
// tests can stand in for a server that needs ffmpeg and an X display.
type gatewayH264Server interface {
	Start() error
	Stop()
	Port() int
}

// newGatewayH264Server builds the work-mode stream server. A variable for tests.
var newGatewayH264Server = func(cfg deskstream.Config) gatewayH264Server {
	srv := deskstream.NewServer(cfg)
	srv.SetSilent()
	return srv
}

// gatewayH264Upstreams is the gateway surface startGatewayH264 needs.
type gatewayH264Upstreams interface {
	AddUpstream(prefix string, up *gateway.Upstream)
}

// startGatewayH264 serves the H.264 desktop stream in citadel work through the
// gateway (citadel-cli#501). The stream server binds loopback only and gets no
// mesh listener: callers reach it at /desktop/h264 on the gateway, behind TLS,
// the desktop permission and the node passcode, exactly like /vnc. The caller
// invokes it only when the desktop permission is on. A node that cannot encode
// (no ffmpeg or X) gets no route and stays on VNC, and the heartbeat's
// h264_gateway stays false. The server stops when ctx ends.
func startGatewayH264(ctx context.Context, gw gatewayH264Upstreams, port int) error {
	srv := newGatewayH264Server(deskstream.Config{
		Host:        "127.0.0.1",
		Port:        port,
		FPS:         15,
		GatewayOnly: true,
	})
	if err := srv.Start(); err != nil {
		return err
	}
	gw.AddUpstream(deskstream.StreamPath, &gateway.Upstream{
		Address:     fmt.Sprintf("127.0.0.1:%d", srv.Port()),
		StripPrefix: false,
		WebSocket:   true,
	})
	go func() {
		<-ctx.Done()
		srv.Stop()
	}()
	return nil
}
