package cmd

import (
	"context"
	"errors"
	"net"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nodesession"
	"tailscale.com/ipn/ipnstate"
)

type stubSessionMesh struct{}

func (stubSessionMesh) BackendStatus(context.Context) (*ipnstate.Status, error) {
	return &ipnstate.Status{BackendState: "Running"}, nil
}

func (stubSessionMesh) Dial(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("no peers in this test")
}

// The worker's session controller offers the mesh attach routes that
// proxy, socks and connect ride instead of starting a second tsnet (#2351),
// and only when given a mesh source.
func TestNodeSessionControlServesMeshAttachRoutes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixed global named pipe cannot be isolated in parallel tests")
	}
	for _, tc := range []struct {
		name string
		mesh network.SessionMeshSource
		want int
	}{
		{"with mesh", stubSessionMesh{}, http.StatusOK},
		{"without mesh", nil, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stop, err := serveNodeSessionControl(dir, nodesession.Worker, cancel, func(context.Context) nodeSessionStatus {
				return nodeSessionStatus{}
			}, nodeSessionWorkerProviders{Mesh: tc.mesh})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			reqCtx, reqCancel := context.WithTimeout(ctx, 2*time.Second)
			defer reqCancel()
			resp, err := network.SessionControlRequest(reqCtx, dir, http.MethodGet, "/citadel/session/v1/mesh/status")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("mesh status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}
