package lanerun

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLaneSourcesNeverUseHostNetworking is the lane-wide counterpart of the
// local-flow argv test: no lane source may contain a host-network flag, so a
// future container launcher cannot quietly put the harness on the host's
// interfaces. It reads source and skips tests, so the negative assertions in
// the other tests do not trip it.
func TestLaneSourcesNeverUseHostNetworking(t *testing.T) {
	dirs := []string{".", "../lanegateway"}
	var files []string
	for _, dir := range dirs {
		m, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	m, err := filepath.Glob("../../cmd/lane*.go")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, m...)
	banned := []string{"--network=host", "--network host", "--net=host", "--net host"}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		for _, b := range banned {
			if strings.Contains(src, b) {
				t.Errorf("%s contains host networking %q", name, b)
			}
		}
	}
}
