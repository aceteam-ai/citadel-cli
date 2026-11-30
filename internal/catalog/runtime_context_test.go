package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestRuntimeContextSelectionPreservesPolicyAndCancellation(t *testing.T) {
	for _, mode := range []string{"valid", "cancelled before", "cancel during", "forced docker", "probe failure"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancelled before" {
				cancel()
			}
			p := probeStubFull(map[string]bool{"podman": true, "docker": true}, true, true, "")
			if mode == "forced docker" {
				p.override = func() string { return "docker" }
			}
			calls := 0
			rt, err := selectContainerRuntimeContext(ctx, p, func(got context.Context, args ...string) ([]byte, error) {
				calls++
				if got != ctx {
					t.Fatal("probe lost caller cancellation")
				}
				if mode == "cancel during" {
					cancel()
					return nil, ctx.Err()
				}
				if mode == "probe failure" {
					return nil, errors.New("synthetic probe refusal")
				}
				if strings.Join(args, " ") == "compose version" {
					return nil, nil
				}
				if strings.Join(args, " ") == "info --format {{.Host.RemoteSocket.Exists}}" {
					return []byte("true\n"), nil
				}
				t.Fatal("unexpected probe command")
				return nil, nil
			})
			if mode == "cancelled before" || mode == "cancel during" {
				if !errors.Is(err, context.Canceled) || rt.EngineBin != "" || calls > 1 {
					t.Fatal("cancelled probe became engine fallback or continued probing")
				}
			} else if err != nil || (mode == "valid" && (rt.EngineBin != "podman" || calls != 2)) || (mode == "forced docker" && (rt.EngineBin != "docker" || calls != 0)) || (mode == "probe failure" && rt.EngineBin != "docker") {
				t.Fatal("context selector changed the existing runtime policy")
			}
		})
	}
}

func TestRuntimeContextCancelledBeforeSelectionDoesNotProbeNativeHost(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if rt, err := SelectContainerRuntimeContext(ctx); !errors.Is(err, context.Canceled) || rt.EngineBin != "" {
		t.Fatal("pre-cancelled selection reached a native runtime")
	}
}
