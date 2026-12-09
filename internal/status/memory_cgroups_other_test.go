//go:build !linux

package status

import "testing"

func TestMemoryCgroupsOmittedWithoutLinuxCgroupV2(t *testing.T) {
	if got := newMemoryCgroupSampler(nativeMemoryCgroupObservation).collect(8); got != nil {
		t.Fatalf("unsupported host reported cgroups: %+v", got)
	}
}
