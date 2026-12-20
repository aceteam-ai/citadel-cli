package cirunner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
)

// PodmanRuntime is the runtime the supervisor drives: always rootless Podman,
// never the host's auto-detected runtime. Auto-detection can fall back to
// docker (for example when Podman has no compose front end, which the CI
// account never needs), and a docker fallback would silently run slots
// outside the CI account's user namespace and cgroup delegation.
func PodmanRuntime() catalog.ContainerRuntime {
	return catalog.ContainerRuntime{EngineBin: "podman", Bin: "podman", Rootless: true}
}

// RequiredControllers are the cgroup controllers a slot's limits need.
var RequiredControllers = []string{"cpu", "memory", "pids"}

// CheckRuntime fails closed unless rt is rootless Podman whose cgroup
// delegation can enforce every slot limit.
func CheckRuntime(rt catalog.ContainerRuntime) error {
	if !rt.IsPodman() || !rt.Rootless {
		return errors.New("ci-runner slots require rootless Podman")
	}
	if _, err := exec.LookPath(rt.EngineBin); err != nil {
		return fmt.Errorf("podman is not installed: %w", err)
	}
	if err := rt.PreflightLimitControllers(RequiredControllers...); err != nil {
		return fmt.Errorf("slot limits cannot be enforced: %w", err)
	}
	return nil
}

type podmanEngine struct{ rt catalog.ContainerRuntime }

// NewPodmanEngine returns the production Engine. Every engine call is built
// through the ContainerRuntime seam (citadel-cli#1041).
func NewPodmanEngine(rt catalog.ContainerRuntime) Engine { return podmanEngine{rt: rt} }

func (e podmanEngine) Run(ctx context.Context, args ...string) error {
	cmd := e.rt.EngineCommandContext(ctx, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("podman %s: %w: %s", args[0], err, msg)
	}
	return nil
}

type podmanProc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *io.PipeReader
	wait  chan error
}

func (e podmanEngine) Start(ctx context.Context, args []string) (SlotProc, error) {
	cmd := e.rt.EngineCommandContext(ctx, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		return nil, err
	}
	p := &podmanProc{cmd: cmd, stdin: stdin, out: pr, wait: make(chan error, 1)}
	go func() {
		err := cmd.Wait()
		_ = pw.Close()
		p.wait <- err
	}()
	return p, nil
}

func (p *podmanProc) Stdin() io.WriteCloser { return p.stdin }
func (p *podmanProc) Output() io.Reader     { return p.out }
func (p *podmanProc) Wait() error           { return <-p.wait }
