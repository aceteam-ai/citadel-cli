package lanesession

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The lane credential is the only credential this package can use: it imports
// nothing that reads the node's device config or token store, and its sources
// never name the device token, an API key variable, or read the environment or
// a file.
func TestPackageCannotReachAnyOtherCredential(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	banned := []string{"internal/nexus", "internal/config", "internal/network", "internal/platform", "internal/nodevault", "internal/memory", "internal/laneenroll"}
	words := []string{"DeviceAPIToken", "device_api_token", "ACETEAM_API_KEY", "os.Getenv", "os.ReadFile", "os.Open", "LookupEnv", "api_token"}
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		n++
		af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			for _, b := range banned {
				if strings.Contains(p, b) {
					t.Errorf("%s imports %s", f, p)
				}
			}
		}
		src, _ := os.ReadFile(f)
		for _, w := range words {
			if strings.Contains(string(src), w) {
				t.Errorf("%s mentions %q", f, w)
			}
		}
	}
	if n == 0 {
		t.Fatal("no sources scanned")
	}
}
