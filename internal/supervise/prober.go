// Package supervise owns local supervision of desired-state modules
// (citadel-cli#2535): health probes, the restart policy with its backoff and
// retry budget, and the crash record kept for each module.
//
// It is deliberately local. Nothing here talks to the control plane, so
// supervision keeps running while the node is disconnected; a caller reads
// Supervisor.Status to report the counts once a connection is back. Every side
// effect goes through an injected seam (Target, CommandRunner, Notifier, the
// clock), so the package is testable with no engine and no network.
//
// Probe rules: an http or tcp probe dials loopback only, with no proxy and no
// redirect, and a command probe is an argv run inside the module's container
// with no shell. Every probe fails closed: an error, a timeout or a missing
// seam is a failed probe, never a pass.
package supervise

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
)

// ProbeKind names a health probe type.
type ProbeKind string

const (
	// ProbeHTTP is a GET on loopback; any 2xx is healthy.
	ProbeHTTP ProbeKind = "http"
	// ProbeTCP is a loopback connect within the timeout.
	ProbeTCP ProbeKind = "tcp"
	// ProbeCommand is an argv run inside the module context; exit 0 is healthy.
	ProbeCommand ProbeKind = "command"
)

const (
	// DefaultProbeTimeout applies when a check names no timeout.
	DefaultProbeTimeout = 5 * time.Second
	// MaxProbeTimeout caps a check's timeout so one probe cannot stall the loop.
	MaxProbeTimeout = 60 * time.Second
	// DefaultProbeInterval applies when a check names no interval.
	DefaultProbeInterval = 10 * time.Second
	// MinProbeInterval keeps a misconfigured check from spinning.
	MinProbeInterval = time.Second
	// DefaultFailureThreshold is the N consecutive failed probes that count as
	// a failure under on_failure.
	DefaultFailureThreshold = 3

	maxCommandArgs  = 64
	maxCommandBytes = 4096
	maxHTTPPathLen  = 1024
	maxBodyDrain    = 64 << 10
)

// HealthCheck is one module's probe declaration.
type HealthCheck struct {
	Kind ProbeKind
	// Port is the loopback port for http and tcp probes.
	Port int
	// Path is the http request path; empty means "/".
	Path string
	// Command is the argv for a command probe. It is never passed to a shell.
	Command []string
	// Timeout bounds one probe; zero means DefaultProbeTimeout.
	Timeout time.Duration
	// Interval is the time between probes; zero means DefaultProbeInterval.
	Interval time.Duration
	// FailureThreshold is the consecutive failures that trigger on_failure;
	// zero means DefaultFailureThreshold.
	FailureThreshold int
}

// Validate refuses a check that could reach anything but loopback or the
// module's own container, or that is malformed.
func (hc HealthCheck) Validate() error {
	if hc.Timeout < 0 || hc.Interval < 0 || hc.FailureThreshold < 0 {
		return errors.New("supervise: negative probe timing")
	}
	switch hc.Kind {
	case ProbeHTTP, ProbeTCP:
		if hc.Port < 1 || hc.Port > 65535 {
			return fmt.Errorf("supervise: %s probe port %d out of range", hc.Kind, hc.Port)
		}
		if len(hc.Command) != 0 {
			return fmt.Errorf("supervise: %s probe takes no command", hc.Kind)
		}
		if hc.Kind == ProbeTCP && hc.Path != "" {
			return errors.New("supervise: tcp probe takes no path")
		}
		if hc.Kind == ProbeHTTP && hc.Path != "" {
			if !strings.HasPrefix(hc.Path, "/") || strings.HasPrefix(hc.Path, "//") {
				return errors.New("supervise: http probe path must be an absolute path")
			}
			if len(hc.Path) > maxHTTPPathLen || strings.ContainsFunc(hc.Path, func(r rune) bool {
				return unicode.IsControl(r) || unicode.IsSpace(r) || r == '#'
			}) {
				return errors.New("supervise: http probe path is not a plain path")
			}
		}
	case ProbeCommand:
		if len(hc.Command) == 0 || hc.Command[0] == "" {
			return errors.New("supervise: command probe needs an argv")
		}
		if hc.Port != 0 || hc.Path != "" {
			return errors.New("supervise: command probe takes no port or path")
		}
		if len(hc.Command) > maxCommandArgs {
			return errors.New("supervise: command probe argv too long")
		}
		total := 0
		for _, a := range hc.Command {
			total += len(a)
			if strings.ContainsRune(a, 0) {
				return errors.New("supervise: command probe argument contains NUL")
			}
		}
		if total > maxCommandBytes {
			return errors.New("supervise: command probe argv too long")
		}
	default:
		return fmt.Errorf("supervise: unknown probe kind %q", hc.Kind)
	}
	return nil
}

func (hc HealthCheck) timeout() time.Duration {
	switch {
	case hc.Timeout <= 0:
		return DefaultProbeTimeout
	case hc.Timeout > MaxProbeTimeout:
		return MaxProbeTimeout
	}
	return hc.Timeout
}

func (hc HealthCheck) interval() time.Duration {
	switch {
	case hc.Interval <= 0:
		return DefaultProbeInterval
	case hc.Interval < MinProbeInterval:
		return MinProbeInterval
	}
	return hc.Interval
}

func (hc HealthCheck) threshold() int {
	if hc.FailureThreshold <= 0 {
		return DefaultFailureThreshold
	}
	return hc.FailureThreshold
}

// CommandRunner runs argv inside the module's context and returns its exit
// code. err is non-nil only when the command could not be run or its exit
// could not be read; a non-zero exit is not an error.
type CommandRunner func(ctx context.Context, argv []string) (exitCode int, err error)

// ContainerCommandRunner runs argv in container through the runtime seam
// (`<engine> exec <container> argv...`). The engine passes each element as one
// argument, so nothing is interpreted by a shell.
func ContainerCommandRunner(rt catalog.ContainerRuntime, container string) CommandRunner {
	return func(ctx context.Context, argv []string) (int, error) {
		if container == "" || strings.HasPrefix(container, "-") {
			return -1, errors.New("supervise: invalid container name")
		}
		cmd := rt.Exec(ctx, append([]string{container}, argv...)...)
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		err := cmd.Run()
		if err == nil {
			return 0, nil
		}
		var ee interface{ ExitCode() int }
		if errors.As(err, &ee) && ctx.Err() == nil && ee.ExitCode() >= 0 {
			return ee.ExitCode(), nil
		}
		return -1, err
	}
}

// ProbeResult is the outcome of one probe.
type ProbeResult struct {
	Healthy bool
	// Reason is a fixed, short description of a failure; it never carries a
	// response body or command output.
	Reason string
}

// Prober runs health checks.
type Prober struct {
	// Command runs command probes; nil fails every command probe closed.
	Command CommandRunner
	// loopback is the address probes dial. It is fixed outside tests.
	loopback string
}

// NewProber builds a prober that dials 127.0.0.1 only.
func NewProber(command CommandRunner) *Prober {
	return &Prober{Command: command, loopback: "127.0.0.1"}
}

// Probe runs hc once. It never returns healthy for an invalid check or a
// missing seam.
func (p *Prober) Probe(ctx context.Context, hc HealthCheck) ProbeResult {
	if err := hc.Validate(); err != nil {
		return ProbeResult{Reason: "invalid_check"}
	}
	ctx, cancel := context.WithTimeout(ctx, hc.timeout())
	defer cancel()
	switch hc.Kind {
	case ProbeTCP:
		return p.probeTCP(ctx, hc)
	case ProbeHTTP:
		return p.probeHTTP(ctx, hc)
	case ProbeCommand:
		return p.probeCommand(ctx, hc)
	}
	return ProbeResult{Reason: "invalid_check"}
}

func (p *Prober) addr(port int) string {
	host := p.loopback
	if host == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func timeoutOr(ctx context.Context, reason string) string {
	if ctx.Err() != nil {
		return "timeout"
	}
	return reason
}

func (p *Prober) probeTCP(ctx context.Context, hc HealthCheck) ProbeResult {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", p.addr(hc.Port))
	if err != nil {
		return ProbeResult{Reason: timeoutOr(ctx, "connect_failed")}
	}
	_ = conn.Close()
	return ProbeResult{Healthy: true}
}

func (p *Prober) probeHTTP(ctx context.Context, hc HealthCheck) ProbeResult {
	path := hc.Path
	if path == "" {
		path = "/"
	}
	target := p.addr(hc.Port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+target+path, nil)
	if err != nil {
		return ProbeResult{Reason: "invalid_check"}
	}
	var d net.Dialer
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			// Dial the fixed loopback address whatever the request names.
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return d.DialContext(ctx, "tcp", target)
			},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return ProbeResult{Reason: timeoutOr(ctx, "request_failed")}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBodyDrain))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return ProbeResult{Reason: "status_" + strconv.Itoa(resp.StatusCode)}
	}
	return ProbeResult{Healthy: true}
}

func (p *Prober) probeCommand(ctx context.Context, hc HealthCheck) ProbeResult {
	if p.Command == nil {
		return ProbeResult{Reason: "no_command_runner"}
	}
	argv := append([]string(nil), hc.Command...)
	code, err := p.Command(ctx, argv)
	if err != nil {
		return ProbeResult{Reason: timeoutOr(ctx, "command_failed")}
	}
	if ctx.Err() != nil {
		return ProbeResult{Reason: "timeout"}
	}
	if code != 0 {
		return ProbeResult{Reason: "exit_" + strconv.Itoa(code)}
	}
	return ProbeResult{Healthy: true}
}
