package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/services"
)

func okSpec() services.SandboxedModuleSpec {
	return services.SandboxedModuleSpec{Name: "extract", Image: "ghcr.io/aceteam-ai/extract-service:latest", ContainerPort: 8100, NetworkIndex: 0}
}

// fakeDeps builds sandboxRuntimeDeps whose behavior the test controls, so the
// probe/guard are exercised without a real container runtime.
func fakeDeps(preflightErr, engineErr error, imagePresent bool) sandboxRuntimeDeps {
	return sandboxRuntimeDeps{
		selectRuntime: func() catalog.ContainerRuntime { return catalog.ContainerRuntime{EngineBin: "docker"} },
		preflight:     func(catalog.ContainerRuntime) error { return preflightErr },
		engineReady:   func(context.Context, catalog.ContainerRuntime) error { return engineErr },
		imagePresent:  func(context.Context, catalog.ContainerRuntime, string) bool { return imagePresent },
		hostExposure:  func(context.Context, catalog.ContainerRuntime) ([]string, error) { return nil, nil },
	}
}

// TestEnsureSandboxedModuleRefusesHostExposure pins the citadel-cli#1293
// mitigation: a sandboxed module can reach the bridge gateway (this host), so
// the guard refuses while any node engine is on all interfaces, and refuses
// when that cannot be determined.
func TestEnsureSandboxedModuleRefusesHostExposure(t *testing.T) {
	ctx := context.Background()

	t.Run("exposed engine -> terminal refusal naming it", func(t *testing.T) {
		d := fakeDeps(nil, nil, true)
		d.hostExposure = func(context.Context, catalog.ContainerRuntime) ([]string, error) { return []string{"ollama"}, nil }
		err := ensureSandboxedModuleAvailable(ctx, okSpec(), d)
		if !errors.Is(err, ErrSandboxedModuleUnavailable) {
			t.Fatalf("err = %v, want a refusal matching ErrSandboxedModuleUnavailable", err)
		}
		var body struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		if jerr := json.Unmarshal([]byte(err.Error()), &body); jerr != nil {
			t.Fatalf("refusal is not JSON: %v", jerr)
		}
		if body.Reason != "sandboxed_module_unavailable" {
			t.Errorf("reason = %q", body.Reason)
		}
		if !strings.Contains(body.Message, "ollama") || !strings.Contains(body.Message, "bind: loopback") {
			t.Errorf("message must name the service and the fix: %q", body.Message)
		}
	})

	t.Run("exposure unknown -> refusal", func(t *testing.T) {
		d := fakeDeps(nil, nil, true)
		d.hostExposure = func(context.Context, catalog.ContainerRuntime) ([]string, error) {
			return nil, errors.New("manifest unreadable")
		}
		if err := ensureSandboxedModuleAvailable(ctx, okSpec(), d); !errors.Is(err, ErrSandboxedModuleUnavailable) || !strings.Contains(err.Error(), "cannot verify host exposure") {
			t.Fatalf("err = %v, want refusal", err)
		}
	})

	t.Run("no exposure check wired -> refusal", func(t *testing.T) {
		d := fakeDeps(nil, nil, true)
		d.hostExposure = nil
		if err := ensureSandboxedModuleAvailable(ctx, okSpec(), d); !errors.Is(err, ErrSandboxedModuleUnavailable) {
			t.Fatalf("err = %v, want refusal", err)
		}
	})

	t.Run("no source installed -> production seam refuses", func(t *testing.T) {
		SetSandboxHostExposureSource(nil)
		if _, err := currentSandboxHostExposure(ctx, catalog.ContainerRuntime{}); err == nil {
			t.Fatal("an uninstalled source must read as unknown")
		}
		SetSandboxHostExposureSource(func(gotCtx context.Context, rt catalog.ContainerRuntime) ([]string, error) {
			if gotCtx != ctx || rt.EngineBin != "docker" {
				return nil, errors.New("caller context or selected runtime was lost")
			}
			return nil, nil
		})
		t.Cleanup(func() { SetSandboxHostExposureSource(nil) })
		if got, err := currentSandboxHostExposure(ctx, catalog.ContainerRuntime{EngineBin: "docker"}); err != nil || len(got) != 0 {
			t.Fatalf("installed source = %v, %v", got, err)
		}
	})
}

func TestSandboxedModuleCapabilitiesPreset(t *testing.T) {
	c := SandboxedModuleCapabilities()
	if !c.CooperativeCancel {
		t.Error("sandboxed module preset must request cooperative cancel")
	}
	if c.Lane != LaneHeavy {
		t.Errorf("Lane = %v, want LaneHeavy", c.Lane)
	}
	if c.Deadline != DeadlineLong {
		t.Errorf("Deadline = %v, want DeadlineLong", c.Deadline)
	}
	// The generic preset must NOT presume a metering posture: a consumer layers
	// its own WorkActions/ReceiptOwner. A non-empty default here would make the
	// runner fail a keyless node closed for every sandboxed job (the #1287
	// fail-closed scope must stay opt-in).
	if len(c.WorkActions) != 0 {
		t.Errorf("WorkActions = %v, want empty (consumer decides metering)", c.WorkActions)
	}
	if c.ReceiptOwner != ReceiptOwnerNone {
		t.Errorf("ReceiptOwner = %v, want ReceiptOwnerNone", c.ReceiptOwner)
	}
}

func TestProbeSandboxedRuntime(t *testing.T) {
	ctx := context.Background()
	t.Run("rootless Podman remains unavailable pending live isolation proof", func(t *testing.T) {
		d := fakeDeps(nil, nil, true)
		d.selectRuntime = func() catalog.ContainerRuntime { return catalog.ContainerRuntime{EngineBin: "podman", Rootless: true} }
		st := probeSandboxedRuntime(ctx, d)
		if st.Available || !strings.Contains(st.Reason, "proof is pending") {
			t.Fatalf("status = %+v", st)
		}
		if err := ensureSandboxedModuleAvailable(ctx, okSpec(), d); !errors.Is(err, ErrSandboxedModuleUnavailable) {
			t.Fatalf("dispatch must refuse rootless Podman: %v", err)
		}
	})

	t.Run("exposure uses the selected runtime and caller context", func(t *testing.T) {
		d := fakeDeps(nil, nil, true)
		selections := 0
		d.selectRuntime = func() catalog.ContainerRuntime {
			selections++
			return catalog.ContainerRuntime{EngineBin: "podman"}
		}
		d.hostExposure = func(gotCtx context.Context, rt catalog.ContainerRuntime) ([]string, error) {
			if gotCtx != ctx || rt.EngineBin != "podman" {
				return nil, errors.New("wrong context or runtime")
			}
			return nil, nil
		}
		st := probeSandboxedRuntime(ctx, d)
		if !st.Available || selections != 1 {
			t.Fatalf("status=%+v runtime selections=%d", st, selections)
		}
	})

	t.Run("preflight fails -> unavailable", func(t *testing.T) {
		st := probeSandboxedRuntime(ctx, fakeDeps(errors.New("cpu controller not delegated"), nil, true))
		if st.Available {
			t.Fatal("expected unavailable when cgroup limits cannot be enforced")
		}
		if st.Reason == "" {
			t.Error("unavailable status must carry a reason")
		}
	})

	t.Run("engine unreachable -> unavailable", func(t *testing.T) {
		st := probeSandboxedRuntime(ctx, fakeDeps(nil, errors.New("cannot connect to docker daemon"), true))
		if st.Available {
			t.Fatal("expected unavailable when runtime is unreachable")
		}
	})

	t.Run("runtime ready -> available", func(t *testing.T) {
		st := probeSandboxedRuntime(ctx, fakeDeps(nil, nil, true))
		if !st.Available {
			t.Fatalf("expected available; reason=%q", st.Reason)
		}
		if st.Reason != "" {
			t.Errorf("available status must have no reason, got %q", st.Reason)
		}
	})

	t.Run("live exposure -> heartbeat unavailable", func(t *testing.T) {
		d := fakeDeps(nil, nil, true)
		d.hostExposure = func(context.Context, catalog.ContainerRuntime) ([]string, error) {
			return []string{"running container"}, nil
		}
		st := probeSandboxedRuntime(ctx, d)
		if st.Available || !strings.Contains(st.Reason, "host exposure detected") {
			t.Fatalf("status = %+v", st)
		}
	})

	t.Run("inspection error -> heartbeat unavailable", func(t *testing.T) {
		d := fakeDeps(nil, nil, true)
		d.hostExposure = func(context.Context, catalog.ContainerRuntime) ([]string, error) {
			return nil, errors.New("inspect failed")
		}
		st := probeSandboxedRuntime(ctx, d)
		if st.Available || !strings.Contains(st.Reason, "cannot verify host exposure") {
			t.Fatalf("status = %+v", st)
		}
	})
}

func TestEnsureSandboxedModuleAvailable(t *testing.T) {
	ctx := context.Background()

	t.Run("runtime unavailable -> typed terminal error", func(t *testing.T) {
		err := ensureSandboxedModuleAvailable(ctx, okSpec(), fakeDeps(errors.New("x"), nil, true))
		if !errors.Is(err, ErrSandboxedModuleUnavailable) {
			t.Fatalf("err = %v, want ErrSandboxedModuleUnavailable", err)
		}
	})

	t.Run("image missing (cannot pull, no network) -> typed terminal error", func(t *testing.T) {
		err := ensureSandboxedModuleAvailable(ctx, okSpec(), fakeDeps(nil, nil, false))
		if !errors.Is(err, ErrSandboxedModuleUnavailable) {
			t.Fatalf("err = %v, want ErrSandboxedModuleUnavailable", err)
		}
	})

	t.Run("runtime ready + image present -> nil", func(t *testing.T) {
		if err := ensureSandboxedModuleAvailable(ctx, okSpec(), fakeDeps(nil, nil, true)); err != nil {
			t.Fatalf("expected available, got %v", err)
		}
	})

	t.Run("invalid spec -> validation error (not the availability sentinel)", func(t *testing.T) {
		bad := okSpec()
		bad.Image = "alpine:latest" // not registry-qualified
		err := ensureSandboxedModuleAvailable(ctx, bad, fakeDeps(nil, nil, true))
		if err == nil {
			t.Fatal("expected a validation error for an unqualified image")
		}
		if errors.Is(err, ErrSandboxedModuleUnavailable) {
			t.Error("a spec validation failure must not masquerade as the availability sentinel")
		}
	})
}

func TestErrSandboxedModuleUnavailableJSONShape(t *testing.T) {
	var body struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(ErrSandboxedModuleUnavailable.Error()), &body); err != nil {
		t.Fatalf("sentinel message is not JSON: %v", err)
	}
	if body.Reason != "sandboxed_module_unavailable" {
		t.Errorf("reason = %q, want sandboxed_module_unavailable", body.Reason)
	}
	if body.Message == "" {
		t.Error("sentinel must carry an actionable message")
	}
}
