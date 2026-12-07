package platform

import "testing"

// The heartbeat checks GPU flavor once per stopped engine and the swap's image
// check and pull run close together; one probe answer must serve them all.
func TestNvidiaGPUCountForComposeCachesProbe_Lane2242(t *testing.T) {
	resetNvidiaGPUCountCacheForTest()
	t.Cleanup(resetNvidiaGPUCountCacheForTest)
	origProbe := nvidiaGPUCountProbe
	t.Cleanup(func() { nvidiaGPUCountProbe = origProbe })

	calls := 0
	nvidiaGPUCountProbe = func() int {
		calls++
		return 2
	}
	for i := 0; i < 3; i++ {
		if got := NvidiaGPUCountForCompose(); got != 2 {
			t.Fatalf("call %d = %d, want 2", i, got)
		}
	}
	if calls != 1 {
		t.Errorf("probes = %d within the TTL, want 1", calls)
	}

	resetNvidiaGPUCountCacheForTest()
	if got := NvidiaGPUCountForCompose(); got != 2 {
		t.Fatalf("after reset = %d, want 2", got)
	}
	if calls != 2 {
		t.Errorf("probes = %d after reset, want 2", calls)
	}
}
