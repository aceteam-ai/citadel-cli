package cmd

import (
	"reflect"
	"testing"
)

// TestExposedManifestServices pins the citadel-cli#1293 source the sandboxed
// module guard reads: only an embedded engine published on all interfaces is
// named, through the same bind resolution `citadel doctor` warns from.
func TestExposedManifestServices(t *testing.T) {
	dir := t.TempDir()
	m := &CitadelManifest{Services: []Service{
		{Name: "vllm"},
		{Name: "ollama", Bind: "all"},
		{Name: "llamacpp", Bind: "loopback"},
		{Name: "not-an-embedded-engine", Bind: "all"},
	}}
	got := exposedManifestServices(m, dir)
	if want := []string{"ollama"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("exposed = %v, want %v", got, want)
	}
	if got := exposedManifestServices(nil, dir); got != nil {
		t.Fatalf("nil manifest = %v, want nil", got)
	}
	if got := exposedManifestServices(&CitadelManifest{Services: []Service{{Name: "ollama"}}}, dir); len(got) != 0 {
		t.Fatalf("default ollama bind is loopback, got %v", got)
	}
}
