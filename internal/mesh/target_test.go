package mesh

import (
	"context"
	"errors"
	"testing"
)

func fixedPeers(ps ...Peer) PeerLister {
	return func(context.Context) ([]Peer, error) { return ps, nil }
}

func TestResolveTargetByHostnameCaseInsensitive(t *testing.T) {
	p, err := ResolveTarget(context.Background(), fixedPeers(
		Peer{Hostname: "gpu-a", IP: "100.64.0.2", Online: true},
		Peer{Hostname: "gpu-b", IP: "100.64.0.3", Online: true},
	), "GPU-B", ResolveOptions{})
	if err != nil || p.IP != "100.64.0.3" {
		t.Fatalf("got %+v %v", p, err)
	}
}

func TestResolveTargetRefusesAddresses(t *testing.T) {
	lister := fixedPeers(Peer{Hostname: "gpu-a", IP: "100.64.0.2", Online: true})
	for _, target := range []string{"100.64.0.2", "10.0.0.5", "127.0.0.1", "::1", "fd7a:115c:a1e0::1"} {
		if _, err := ResolveTarget(context.Background(), lister, target, ResolveOptions{}); !errors.Is(err, ErrTargetIsAddress) {
			t.Errorf("%q: err = %v, want ErrTargetIsAddress", target, err)
		}
	}
}

func TestResolveTargetSkipsOfflineAndSelf(t *testing.T) {
	lister := fixedPeers(
		Peer{Hostname: "gpu-a", IP: "100.64.0.2", Online: false},
		Peer{Hostname: "me", IP: "100.64.0.9", Online: true},
	)
	if _, err := ResolveTarget(context.Background(), lister, "gpu-a", ResolveOptions{}); !errors.Is(err, ErrTargetNotFound) {
		t.Errorf("offline peer: %v", err)
	}
	if _, err := ResolveTarget(context.Background(), lister, "me", ResolveOptions{SelfIP: "100.64.0.9"}); !errors.Is(err, ErrTargetNotFound) {
		t.Errorf("self: %v", err)
	}
}

func TestResolveTargetAmbiguousHostname(t *testing.T) {
	lister := fixedPeers(
		Peer{Hostname: "dup", IP: "100.64.0.2", Online: true},
		Peer{Hostname: "dup", IP: "100.64.0.3", Online: true},
	)
	if _, err := ResolveTarget(context.Background(), lister, "dup", ResolveOptions{}); !errors.Is(err, ErrTargetAmbiguous) {
		t.Errorf("err = %v", err)
	}
}

func TestResolveTargetByStableIDResolvesThroughWhoIs(t *testing.T) {
	lister := fixedPeers(
		Peer{Hostname: "gpu-a", IP: "100.64.0.2", Online: true},
		Peer{Hostname: "gpu-b", IP: "100.64.0.3", Online: true},
	)
	identify := func(_ context.Context, ip string) (string, string, error) {
		switch ip {
		case "100.64.0.2":
			return "nodekey:aaa", "node-a", nil
		case "100.64.0.3":
			return "nodekey:bbb", "node-b", nil
		}
		return "", "", errors.New("unknown")
	}
	p, err := ResolveTarget(context.Background(), lister, "nodekey:bbb", ResolveOptions{Identify: identify})
	if err != nil || p.IP != "100.64.0.3" {
		t.Fatalf("by stable id: %+v %v", p, err)
	}
	p, err = ResolveTarget(context.Background(), lister, "node-a", ResolveOptions{Identify: identify})
	if err != nil || p.IP != "100.64.0.2" {
		t.Fatalf("by node name: %+v %v", p, err)
	}
	if _, err := ResolveTarget(context.Background(), lister, "nodekey:zzz", ResolveOptions{Identify: identify}); !errors.Is(err, ErrTargetNotFound) {
		t.Errorf("unknown id: %v", err)
	}
	// Without an identifier a stable id cannot match anything.
	if _, err := ResolveTarget(context.Background(), lister, "nodekey:bbb", ResolveOptions{}); !errors.Is(err, ErrTargetNotFound) {
		t.Errorf("no identifier: %v", err)
	}
}

func TestResolveTargetEmpty(t *testing.T) {
	if _, err := ResolveTarget(context.Background(), fixedPeers(), "  ", ResolveOptions{}); !errors.Is(err, ErrTargetEmpty) {
		t.Errorf("err = %v", err)
	}
}
