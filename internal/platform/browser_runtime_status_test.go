package platform

import (
	"errors"
	"testing"
)

// citadel-cli#1766: the heartbeat state is a closed set, never engine text.
func TestBrowserRuntimeStateIsClosed(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{nil, BrowserRuntimeReady},
		{errContainerImageUnknown, BrowserRuntimeImageAbsent},
		{errors.New("container engine unreachable: dial /run/docker.sock"), BrowserRuntimeUnavailable},
		{errImagePlatformMismatch, BrowserRuntimeUnavailable},
	}
	for _, c := range cases {
		if got := browserRuntimeState(c.err); got != c.want {
			t.Errorf("browserRuntimeState(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

func TestBrowserRuntimeSnapshot(t *testing.T) {
	m := newCobrowseSessionManager(t.TempDir(), 3)
	m.sessions["a"] = &cobrowseSession{id: "a"}

	t.Run("not configured", func(t *testing.T) {
		n := 0
		st := browserRuntimeSnapshot(&selectingRunner{host: markerRunner{"host", &n}}, m)
		want := BrowserRuntimeStatus{State: BrowserRuntimeNotConfigured, SlotsTotal: 3, SlotsInUse: 1}
		if st != want {
			t.Fatalf("got %+v, want %+v", st, want)
		}
	})

	t.Run("ready", func(t *testing.T) {
		f := &fakeEngine{}
		n := 0
		s := &selectingRunner{host: markerRunner{"host", &n}, container: newTestRunner(f, false)}
		st := browserRuntimeSnapshot(s, m)
		if st.State != BrowserRuntimeReady || st.ImageDigest != imageDigest(testImage) || st.ImageDigest == "" {
			t.Fatalf("got %+v", st)
		}
		if f.has("pull") != 0 {
			t.Fatal("the heartbeat read must never pull")
		}
	})

	t.Run("image absent", func(t *testing.T) {
		f := &fakeEngine{failOn: "image inspect"}
		n := 0
		s := &selectingRunner{host: markerRunner{"host", &n}, container: newTestRunner(f, false)}
		if st := browserRuntimeSnapshot(s, m); st.State != BrowserRuntimeImageAbsent {
			t.Fatalf("got %+v", st)
		}
		if f.has("pull") != 0 {
			t.Fatal("the heartbeat read must never pull")
		}
	})
}

func TestImageDigest(t *testing.T) {
	if got := imageDigest("registry.example/browser-runtime:v1@sha256:ab"); got != "sha256:ab" {
		t.Fatalf("got %q", got)
	}
	if got := imageDigest("registry.example/browser-runtime:v1"); got != "" {
		t.Fatalf("got %q", got)
	}
}
