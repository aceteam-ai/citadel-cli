//go:build linux

package lanegateway

import "testing"

func TestHardenMemoryMakesTheProcessNonDumpable(t *testing.T) {
	if err := HardenMemory(); err != nil {
		t.Fatal(err)
	}
	if ok, err := memoryHardened(); err != nil || !ok {
		t.Fatalf("dumpable flag still set (%v, %v)", ok, err)
	}
}
