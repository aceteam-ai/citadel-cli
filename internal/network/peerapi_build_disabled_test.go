//go:build ts_omit_peerapiserver

package network

import (
	"testing"

	"tailscale.com/feature/buildfeatures"
)

// This test runs with the same feature tag as the packaged CLI. It does not
// start tsnet, contact a coordinator, read state or create a native listener.
func TestPackagedMeshFeatureSelection(t *testing.T) {
	if buildfeatures.HasPeerAPIServer {
		t.Fatal("packaged feature selection still includes the peer server")
	}
	if !buildfeatures.HasPeerAPIClient {
		t.Fatal("server feature selection unexpectedly removed the peer client")
	}
}
