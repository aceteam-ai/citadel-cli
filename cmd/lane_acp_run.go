// cmd/lane_acp_run.go
//
// `citadel lane acp-run` is the experimental entry point for the ACP
// harness adapter (citadel-cli#2265). internal/acpsession owns the
// supervision; this file only resolves the node-local inputs (registry entry,
// invoking user, harness binary) and prints the supervisor's events and lane
// states as JSON lines on stdout.
//
// It is the one place a seat-authenticated harness may run: `lane run` still
// refuses seat entries (seat_auth_unsupported). The harness runs as the
// invoking user, whose own signed-in seat it uses; nothing here reads, copies
// or renders that credential.
//
// Two modes. With --prompt-file the one prompt comes from a file or stdin and
// the command exits when it has been served. With --session <lane-name> the
// lane takes its work from the platform's session inbox through
// internal/lanesession, using only a lane-scoped credential from the
// CredentialProvider seam: there is no fallback to the node's device token or
// to any API key, and until the node's sealed lane credential store exists the
// production provider reports "not provisioned" and the lane does not start.
package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/acpsession"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
	"github.com/aceteam-ai/citadel-cli/internal/lanerun"
	"github.com/aceteam-ai/citadel-cli/internal/lanesession"
	"github.com/spf13/cobra"
)

// laneACPRunDeps are the seams newLaneACPRunCommand runs on, so tests never
// resolve the real user, find or start a harness.
type laneACPRunDeps struct {
	registry  func() (*harnessregistry.Registry, error)
	supported func() bool
	identity  func(homeOverride string) (acpsession.Identity, error)
	resolve   func(name, searchPath string) (string, bool)
	getwd     func() (string, error)
	checkDir  func(string) error
	run       func(ctx context.Context, cfg acpsession.Config) error

	// Platform mode (--session). credentials is the only source of a bearer;
	// apiURL can only name a URL and has no access to any token.
	credentials func() lanesession.CredentialProvider
	apiURL      func(flagValue string) string
	newPlatform func(lanesession.HTTPConfig) (lanesession.Platform, error)
}

func liveLaneACPRunDeps() laneACPRunDeps {
	return laneACPRunDeps{
		registry:  harnessregistry.Default,
		supported: lanerun.PlatformSupported,
		identity: func(home string) (acpsession.Identity, error) {
			return acpsession.CurrentIdentity(home, os.Getenv("PATH"))
		},
		resolve:  lanerun.ResolveBinary,
		getwd:    os.Getwd,
		checkDir: acpsession.CheckDir,
		// Until the node's sealed lane credential store exists nothing can
		// supply a lane bearer, and nothing else is tried.
		credentials: func() lanesession.CredentialProvider { return lanesession.NotProvisioned{} },
		apiURL:      resolveLaneAPIURL,
		newPlatform: func(c lanesession.HTTPConfig) (lanesession.Platform, error) { return lanesession.NewClient(c) },
		run: func(ctx context.Context, cfg acpsession.Config) error {
			s, err := acpsession.New(cfg)
			if err != nil {
				return err
			}
			return s.Run(ctx)
		},
	}
}

// resolveLaneAPIURL picks the platform origin: the flag, the ACETEAM_URL
// variable, the URL saved by enrollment, then the public default. Only a URL is
// read from the saved configuration.
func resolveLaneAPIURL(flagValue string) string {
	for _, u := range []string{flagValue, os.Getenv("ACETEAM_URL"), getAPIURLFromConfig(), "https://aceteam.ai"} {
		if u != "" {
			return strings.TrimRight(u, "/")
		}
	}
	return ""
}

func newLaneACPRunCommand(d laneACPRunDeps) *cobra.Command {
	var harness, promptFile, cwd, home string
	var session, apiURL, eventsSession, replyTo string
	var kinds []string
	var turnTimeout time.Duration
	c := &cobra.Command{
		Use:   "acp-run",
		Short: "Experimental: run a harness's ACP server as a supervised lane (one prompt, or a platform session)",
		Long: `Starts the harness's Agent Client Protocol server as a supervised child, opens
one session, sends the prompt as one turn and prints the events and lane states
as JSON lines on stdout.

Only seat-authenticated harnesses are served: the harness runs as the invoking
user, with that user's home, where it is already signed in. The argv is the
registry's fixed launch row and the environment is a short allowlist. Every
permission request is refused unless --allow-tool-kind names its tool kind.
The permission policy is advisory: the tool kind in a permission request is
reported by the harness, which runs its own tools and may label a request
wrongly or never ask. It constrains a cooperative harness only; the node does
not sandbox what the harness does.

The working directory must be owned by you and not writable by others.
Experimental. With --prompt-file the prompt is read once and the command exits
after the turn. With --session <lane-name> the lane serves the platform session
inbox of that name instead, one message at a time: the harness's final output
is sent back to the sender, and the lane's state is reported as heartbeats.
Platform mode uses only a lane-scoped credential for that session name; it never
uses the node's device token or an API key, and it does not start while no lane
credential is provisioned.`,
		Example: `  citadel lane acp-run --harness agy --prompt-file task.txt
  citadel lane acp-run --harness agy --session my-lane`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if !d.supported() {
				return fmt.Errorf("acp-run needs Linux process containment")
			}
			if (session == "") == (promptFile == "") {
				return fmt.Errorf("give exactly one of --prompt-file or --session")
			}
			if session == "" && (apiURL != "" || eventsSession != "" || replyTo != "") {
				return fmt.Errorf("--api-url, --events-session and --reply-to are for --session")
			}
			parent := cmd.Context()
			if parent == nil {
				parent = context.Background()
			}
			var creds lanesession.CredentialProvider
			var origin string
			if session != "" {
				if d.credentials == nil || d.newPlatform == nil || d.apiURL == nil {
					return fmt.Errorf("platform mode is not available")
				}
				// Before anything else: no lane credential, no lane. Nothing is
				// started, resolved or sent.
				// The bearer is only ever offered to the origin the provider was
				// issued it for; the origin comes from a flag or the environment.
				var oerr error
				if origin, oerr = lanesession.Origin(d.apiURL(apiURL)); oerr != nil {
					return fmt.Errorf("--api-url: %w", oerr)
				}
				creds = d.credentials()
				if err := lanesession.CheckCredential(parent, creds, origin, session); err != nil {
					if errors.Is(err, lanesession.ErrBadLaneName) {
						return fmt.Errorf("--session: %w", err)
					}
					return fmt.Errorf("the lane %q cannot start: %w (a lane-scoped credential is required; the node's device token is never used)", session, err)
				}
			}
			reg, err := d.registry()
			if err != nil {
				return err
			}
			entry, ok := reg.Lookup(harness)
			if !ok {
				return fmt.Errorf("harness %q is not in the registry", harness)
			}
			if entry.AuthMode() != harnessregistry.AuthSeat {
				return acpsession.ErrNotSeat
			}
			if _, ok := entry.ACPLaunchArgs(); !ok {
				return fmt.Errorf("harness %s does not declare ACP support", entry.ID)
			}
			var policy acpsession.PermissionPolicy = acpsession.DenyAll{}
			if len(kinds) > 0 {
				if policy, err = acpsession.NewKindPolicy(kinds...); err != nil {
					return err
				}
			}
			var text string
			if promptFile != "" {
				if promptFile == "-" {
					text, err = readBounded(cmd.InOrStdin(), acpsession.MaxPromptBytes)
				} else {
					text, err = readBoundedFile(promptFile, acpsession.MaxPromptBytes)
				}
				if err != nil {
					return fmt.Errorf("prompt is unreadable or too large")
				}
			}
			dir := cwd
			if dir == "" {
				if dir, err = d.getwd(); err != nil {
					return err
				}
			}
			if dir, err = filepath.Abs(dir); err != nil {
				return err
			}
			if err := d.checkDir(dir); err != nil {
				return fmt.Errorf("working directory %w", err)
			}
			id, err := d.identity(home)
			if err != nil {
				return err
			}
			binary, found := d.resolve(entry.Binary, id.Path)
			if !found {
				return fmt.Errorf("the harness executable %q was not found or is not trustworthy", entry.Binary)
			}
			ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			sink := newJSONLaneSink(cmd.OutOrStdout())
			if session != "" {
				return runPlatformLane(ctx, cmd, d, creds, sink, session, origin, eventsSession, replyTo, acpsession.Config{
					Entry: entry, Binary: binary, Identity: id, Dir: dir, Policy: policy, TurnTimeout: turnTimeout,
				})
			}
			work := acpsession.NewStaticWork(acpsession.Prompt{ID: "prompt-1", Text: text})
			cfg := acpsession.Config{
				Entry: entry, Binary: binary, Identity: id, Dir: dir,
				Work: work, Sink: sink, Policy: policy, TurnTimeout: turnTimeout,
			}
			if err := d.run(ctx, cfg); err != nil {
				return err
			}
			if r := work.Results(); len(r) != 1 || r[0].Outcome != acpsession.TurnCompleted {
				outcome := "not run"
				if len(r) == 1 {
					outcome = string(r[0].Outcome)
				}
				return fmt.Errorf("the prompt ended %s", outcome)
			}
			return nil
		},
	}
	c.Flags().StringVar(&harness, "harness", "", "Registry id or alias of a seat-authenticated harness (required)")
	c.Flags().StringVar(&promptFile, "prompt-file", "", "File holding the prompt, or - to read it from stdin (one of --prompt-file or --session)")
	c.Flags().StringVar(&session, "session", "", "Platform mode: serve the session inbox of this lane session name (one of --prompt-file or --session)")
	c.Flags().StringVar(&apiURL, "api-url", "", "Platform mode: platform origin (default: ACETEAM_URL, the enrolled URL, or https://aceteam.ai)")
	c.Flags().StringVar(&eventsSession, "events-session", "", "Platform mode: control-plane session UUID to stream events to (default: events are not streamed)")
	c.Flags().StringVar(&replyTo, "reply-to", "", "Platform mode: send every reply to this session instead of the message's sender")
	c.Flags().StringVar(&cwd, "cwd", "", "Working directory of the session; must be owned by you and not world-writable (default: the current directory)")
	c.Flags().StringVar(&home, "home", "", "Home directory holding the harness's seat (default: the invoking user's home)")
	c.Flags().StringSliceVar(&kinds, "allow-tool-kind", nil, "Tool kind whose permission requests are allowed (default: none; all are refused)")
	c.Flags().DurationVar(&turnTimeout, "turn-timeout", 0, "Longest a turn may run before it is cancelled (default 30m)")
	_ = c.MarkFlagRequired("harness")
	return c
}

// runPlatformLane serves the platform session inbox with the supervisor. The
// lane registers first (a lane that cannot register does not start), replies
// and state go out through the bridge, and Close flushes what is queued.
func runPlatformLane(ctx context.Context, cmd *cobra.Command, d laneACPRunDeps, creds lanesession.CredentialProvider,
	sink *jsonLaneSink, lane, origin, eventsSession, replyTo string, cfg acpsession.Config) error {
	plat, err := d.newPlatform(lanesession.HTTPConfig{
		BaseURL:     origin,
		Credentials: creds,
		OnAnomaly:   sink.warn,
	})
	if err != nil {
		return fmt.Errorf("platform client: %w", err)
	}
	errOut := cmd.ErrOrStderr()
	bridge, err := lanesession.New(lanesession.Config{
		Lane: lane, Platform: plat, ReplyTo: replyTo, EventSessionID: eventsSession,
		Logf: func(f string, a ...any) { fmt.Fprintf(errOut, "lane %s: %s\n", lane, fmt.Sprintf(f, a...)) },
	})
	if err != nil {
		return err
	}
	if err := bridge.Start(ctx); err != nil {
		return err
	}
	defer func() {
		flush, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		bridge.Close(flush)
	}()
	cfg.Work = bridge
	cfg.Sink = teeLaneSink{json: sink, bridge: bridge}
	// A lane that can no longer continue (its credential was refused, say) stops
	// the supervisor at once instead of at the next message.
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	go func() {
		select {
		case <-bridge.Failed():
			stopRun()
		case <-runCtx.Done():
		}
	}()
	err = d.run(runCtx, cfg)
	if ferr := bridge.Err(); ferr != nil {
		return ferr
	}
	return err
}

// teeLaneSink prints events and states and also hands them to the bridge.
type teeLaneSink struct {
	json   *jsonLaneSink
	bridge *lanesession.Bridge
}

func (t teeLaneSink) Event(e acpsession.Event) { t.json.Event(e); t.bridge.Event(e) }
func (t teeLaneSink) State(s acpsession.LaneState) {
	t.json.State(s)
	t.bridge.State(s)
}

func readBounded(r io.Reader, max int64) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil || int64(len(b)) > max {
		return "", fmt.Errorf("too large")
	}
	return string(b), nil
}

// jsonLaneSink prints events and lane states, one JSON object per line.
type jsonLaneSink struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func newJSONLaneSink(w io.Writer) *jsonLaneSink { return &jsonLaneSink{enc: json.NewEncoder(w)} }

type laneEventLine struct {
	Type       string `json:"type"`
	Kind       string `json:"kind"`
	Turn       int    `json:"turn,omitempty"`
	PromptID   string `json:"prompt_id,omitempty"`
	Text       string `json:"text,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolKind   string `json:"tool_kind,omitempty"`
	Status     string `json:"status,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

type laneStateLine struct {
	Type   string `json:"type"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// warn prints a warning line; kind is a fixed word.
func (s *jsonLaneSink) warn(kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.enc.Encode(struct {
		Type string `json:"type"`
		Kind string `json:"kind"`
	}{"warning", kind})
}

func (s *jsonLaneSink) Event(e acpsession.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.enc.Encode(laneEventLine{Type: "event", Kind: string(e.Kind), Turn: e.Turn, PromptID: e.PromptID, Text: e.Text,
		ToolCallID: e.ToolCallID, ToolKind: e.ToolKind, Status: e.Status, StopReason: e.StopReason, Detail: e.Detail})
}

func (s *jsonLaneSink) State(st acpsession.LaneState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.enc.Encode(laneStateLine{Type: "state", State: string(st.Kind), Reason: st.Reason})
}
