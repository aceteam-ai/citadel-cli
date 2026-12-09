package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/mesh"
)

func TestMeshProbeErrorsVisibleWithoutCredentials(t *testing.T) {
	var out bytes.Buffer
	writeMeshProbeErrors(&out, &mesh.Inventory{Nodes: []mesh.NodeInventory{
		{Hostname: "peer-a", IP: "100.64.0.2", Error: "status endpoint returned 403: access requires verified mesh identity or an authorized org token"},
		{Hostname: "peer-b", IP: "100.64.0.3", Error: "status endpoint returned 503"},
	}})
	got := out.String()
	for _, want := range []string{"peer-a (100.64.0.2): status endpoint returned 403", "verified mesh identity or an authorized org token", "peer-b (100.64.0.3): status endpoint returned 503"} {
		if !strings.Contains(got, want) {
			t.Errorf("visible probe errors %q missing %q", got, want)
		}
	}
	if strings.Contains(strings.ToLower(got), "authorization:") || strings.Contains(got, "Bearer ") {
		t.Errorf("visible probe errors included a credential header: %q", got)
	}
}
