package status

import (
	"reflect"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestBrowserRuntimeFromClampsFreeSlots(t *testing.T) {
	got := browserRuntimeFrom(platform.BrowserRuntimeStatus{State: platform.BrowserRuntimeReady, ImageDigest: "sha256:ab", SlotsTotal: 4, SlotsInUse: 1})
	if *got != (BrowserRuntime{State: "ready", ImageDigest: "sha256:ab", SlotsTotal: 4, SlotsFree: 3}) {
		t.Fatalf("got %+v", got)
	}
	if got := browserRuntimeFrom(platform.BrowserRuntimeStatus{SlotsTotal: 2, SlotsInUse: 5}); got.SlotsFree != 0 {
		t.Fatalf("free slots went negative: %+v", got)
	}
}

func TestWithTagDoesNotWriteSharedSlice(t *testing.T) {
	base := make([]string, 2, 8)
	base[0], base[1] = "cpu:general", "browser"
	off := withTag(base, BrowserTag, false)
	if !reflect.DeepEqual(off, []string{"cpu:general"}) {
		t.Fatalf("off: %v", off)
	}
	on := withTag(base[:1], BrowserTag, true)
	if !reflect.DeepEqual(on, []string{"cpu:general", "browser"}) {
		t.Fatalf("on: %v", on)
	}
	if base[1] != "browser" {
		t.Fatal("withTag wrote into the caller's backing array")
	}
	if got := withTag(nil, BrowserTag, false); got != nil {
		t.Fatalf("an absent tag left off must keep the slice unchanged: %v", got)
	}
}

// citadel-cli#1766: the `browser` tag follows the runtime state of the same
// read, live on every collection, and never leaks into the cached caps.
func TestCollectorBrowserTagFollowsRuntime(t *testing.T) {
	state := platform.BrowserRuntimeReady
	caps := &NodeCapabilities{Tags: []string{"cpu:general"}}
	c := NewCollector(CollectorConfig{
		NodeName:     "test-node",
		Capabilities: caps,
		BrowserRuntime: func() platform.BrowserRuntimeStatus {
			return platform.BrowserRuntimeStatus{State: state, SlotsTotal: 2}
		},
	})
	st, err := c.Collect()
	if err != nil {
		t.Fatal(err)
	}
	if st.BrowserRuntime == nil || st.BrowserRuntime.State != "ready" || st.BrowserRuntime.SlotsFree != 2 {
		t.Fatalf("block: %+v", st.BrowserRuntime)
	}
	if !hasTag(st.Capabilities.Tags, BrowserTag) {
		t.Fatalf("ready runtime must advertise browser: %v", st.Capabilities.Tags)
	}
	if hasTag(caps.Tags, BrowserTag) {
		t.Fatal("the cached capabilities were mutated")
	}

	state = platform.BrowserRuntimeUnavailable
	st, err = c.Collect()
	if err != nil {
		t.Fatal(err)
	}
	if hasTag(st.Capabilities.Tags, BrowserTag) {
		t.Fatalf("unavailable runtime must not advertise browser: %v", st.Capabilities.Tags)
	}
}

func TestCollectorWithoutBrowserRuntimeOmitsBlock(t *testing.T) {
	st, err := NewCollector(CollectorConfig{NodeName: "test-node"}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if st.BrowserRuntime != nil || hasTag(st.Capabilities.Tags, BrowserTag) {
		t.Fatalf("no provider must leave the heartbeat unchanged: %+v", st.BrowserRuntime)
	}
}
