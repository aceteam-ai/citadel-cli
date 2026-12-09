//go:build !linux

package status

import "testing"

func TestNonLinuxHostMemorySourcesAreAbsent(t *testing.T) {
	if nativeHostMemoryProbes().read != nil {
		t.Fatal("non-Linux host exposed Linux proc sources")
	}
}
