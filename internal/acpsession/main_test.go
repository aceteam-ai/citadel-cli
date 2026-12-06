//go:build unix

package acpsession

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// The fake ACP server is this binary started by the supervisor with the
	// registry's launch argv.
	if len(os.Args) >= 2 && os.Args[1] == "acp" {
		fakeMain()
		os.Exit(0)
	}
	if runPdeathParent() {
		os.Exit(0)
	}
	os.Exit(m.Run())
}
