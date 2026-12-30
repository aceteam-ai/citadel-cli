package status

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

// withH264 forces the cached encode capability and the stream-server liveness
// for one test, restoring both afterwards.
func withH264(t *testing.T, capable, serving bool) {
	t.Helper()
	detectStaticCaps()
	prevCap, prevServing := cachedH264, h264Serving
	cachedH264 = capable
	h264Serving = func() bool { return serving }
	t.Cleanup(func() {
		cachedH264 = prevCap
		h264Serving = prevServing
	})
}

// TestH264AdvertisedOnlyWhileStreamServerRuns pins citadel-cli#2440: a node
// that can encode H.264 but runs no stream server (citadel work mode) must not
// advertise h264, or the web viewer latches onto a stream nothing serves.
func TestH264AdvertisedOnlyWhileStreamServerRuns(t *testing.T) {
	cases := []struct {
		name             string
		capable, serving bool
		wantH264         bool
	}{
		{"capable, no server (work mode)", true, false, false},
		{"capable, server running", true, true, true},
		{"not capable, server running", false, true, false},
		{"not capable, no server", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withH264(t, tc.capable, tc.serving)
			caps := &NodeCapabilities{}
			populateCapabilityFlags(caps, 0, config.DefaultPermissions())
			if caps.H264 == nil || *caps.H264 != tc.wantH264 {
				t.Fatalf("h264 = %v, want %v", caps.H264, tc.wantH264)
			}
			if caps.H264Capable == nil || *caps.H264Capable != tc.capable {
				t.Fatalf("h264_capable = %v, want %v", caps.H264Capable, tc.capable)
			}
		})
	}
}

// TestH264GatewayFlag pins citadel-cli#501: work mode serves H.264 only through
// the gateway route, which it advertises as h264_gateway (capable, a
// gateway-only server running, desktop permission on) while h264 stays false
// because nothing listens on the raw mesh port.
func TestH264GatewayFlag(t *testing.T) {
	cases := []struct {
		name                    string
		capable, gwServing, dsk bool
		want                    bool
	}{
		{"all present", true, true, true, true},
		{"desktop permission off", true, true, false, false},
		{"no gateway server", true, false, true, false},
		{"cannot encode", false, true, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withH264(t, tc.capable, false)
			prev := h264GatewayServing
			h264GatewayServing = func() bool { return tc.gwServing }
			t.Cleanup(func() { h264GatewayServing = prev })

			perms := config.DefaultPermissions()
			perms.Desktop = tc.dsk
			caps := &NodeCapabilities{}
			populateCapabilityFlags(caps, 0, perms)
			if caps.H264Gateway == nil || *caps.H264Gateway != tc.want {
				t.Fatalf("h264_gateway = %v, want %v", caps.H264Gateway, tc.want)
			}
			if caps.H264 == nil || *caps.H264 {
				t.Fatalf("h264 = %v, want false with no mesh server", caps.H264)
			}
			b, err := json.Marshal(caps)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(b), `"h264_gateway":`) {
				t.Errorf("missing h264_gateway key in %s", b)
			}
		})
	}
}

// TestH264CapableJSONKey pins the wire name of the informational field.
func TestH264CapableJSONKey(t *testing.T) {
	withH264(t, true, false)
	caps := &NodeCapabilities{}
	populateCapabilityFlags(caps, 0, config.DefaultPermissions())
	b, err := json.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, want := range []string{`"h264":false`, `"h264_capable":true`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
}
