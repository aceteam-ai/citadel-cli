//go:build linux

package cmd

import (
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
)

func TestCIStatusUIDMatchIncludesSavedAndSubordinate(t *testing.T) {
	ranges := []cirunner.IDRange{{First: 990, Last: 990}, {First: 100000, Last: 165535}}
	for _, tc := range []struct {
		status string
		want   bool
	}{
		{"Name:\tworker\nUid:\t1001\t1001\t990\t1001\n", true},
		{"Uid:\t1001\t100001\t1001\t1001\n", true},
		{"Uid:\t1001\t1001\t1001\t1001\n", false},
		{"Uid:\t1001\t1001\n", false},
	} {
		if got := ciStatusHasUID([]byte(tc.status), ranges); got != tc.want {
			t.Errorf("status %q: got %t, want %t", tc.status, got, tc.want)
		}
	}
}
