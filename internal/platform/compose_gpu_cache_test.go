package platform

import (
	"testing"
	"time"
)

// The heartbeat checks GPU flavor once per stopped engine and the swap's image
// check and pull run close together; one probe answer must serve them all, and
// it must expire after the TTL.
func TestNvidiaGPUCountForComposeCachesProbe(t *testing.T) {
	resetNvidiaGPUCountCacheForTest()
	t.Cleanup(resetNvidiaGPUCountCacheForTest)
	origProbe, origNow := nvidiaGPUCountProbe, nvidiaGPUCountNow
	t.Cleanup(func() { nvidiaGPUCountProbe, nvidiaGPUCountNow = origProbe, origNow })

	calls := 0
	nvidiaGPUCountProbe = func() int {
		calls++
		return 2
	}
	now := time.Unix(1_000_000, 0)
	nvidiaGPUCountNow = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if got := NvidiaGPUCountForCompose(); got != 2 {
			t.Fatalf("call %d = %d, want 2", i, got)
		}
	}
	if calls != 1 {
		t.Errorf("probes = %d within the TTL, want 1", calls)
	}

	// Still inside the TTL: the cached answer is reused, not re-probed.
	now = now.Add(nvidiaGPUCountCacheTTL - time.Second)
	if got := NvidiaGPUCountForCompose(); got != 2 {
		t.Fatalf("inside TTL = %d, want 2", got)
	}
	if calls != 1 {
		t.Errorf("probes = %d inside the TTL, want 1", calls)
	}

	// Past the TTL the cached answer must expire and the next call re-probe.
	now = now.Add(2 * time.Second)
	if got := NvidiaGPUCountForCompose(); got != 2 {
		t.Fatalf("past TTL = %d, want 2", got)
	}
	if calls != 2 {
		t.Errorf("probes = %d past the TTL, want 2", calls)
	}

	resetNvidiaGPUCountCacheForTest()
	if got := NvidiaGPUCountForCompose(); got != 2 {
		t.Fatalf("after reset = %d, want 2", got)
	}
	if calls != 3 {
		t.Errorf("probes = %d after reset, want 3", calls)
	}
}
