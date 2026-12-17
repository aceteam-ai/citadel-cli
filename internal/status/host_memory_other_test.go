//go:build !linux

package status

import "testing"

func TestNonLinuxHostMemorySourcesAreAbsent(t *testing.T) {
	if nativeHostMemoryProbes().read != nil {
		t.Fatal("non-Linux host exposed Linux proc sources")
	}
}

func TestNonLinuxCPUPressureAndIntervalAreAbsent(t *testing.T) {
	if nativeCapacityProbes().pressure != nil {
		t.Fatal("non-Linux host exposed PSI sources")
	}
	var out SystemMetrics
	collectHostMemoryMetrics(&out, &hostMemorySampler{}, nativeHostMemoryProbes())
	if out.CPUPercentInterval != nil || out.PSICPUSomeAvg10 != nil {
		t.Fatal("non-Linux host emitted interval CPU or CPU pressure")
	}
}
