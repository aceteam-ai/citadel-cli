// cmd/lane_acp_run.go
//
// `citadel lane acp-run` is the experimental, hidden entry point for the ACP
// harness adapter (citadel-cli#2265, slice 1). internal/acpsession owns the
// supervision; this file only resolves the node-local inputs (registry entry,
// invoking user, harness binary), reads one prompt, and prints the supervisor's
// events and lane states as JSON lines on stdout.
//
// It is the one place a seat-authenticated harness may run: `lane run` still
// refuses seat entries (seat_auth_unsupported). The harness runs as the
// invoking user, whose own signed-in seat it uses; nothing here reads, copies
// or renders that credential. Platform session-inbox, heartbeat and channel
// wiring is a later slice, so there is no platform work source: the prompt
// comes from a file or stdin and the command exits when it has been served.
package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/acpsession"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
	"github.com/aceteam-ai/citadel-cli/internal/lanerun"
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
		run: func(ctx context.Context, cfg acpsession.Config) error {
			s, err := acpsession.New(cfg)
			if err != nil {
				return err
			}
			return s.Run(ctx)
		},
	}
}

func newLaneACPRunCommand(d laneACPRunDeps) *cobra.Command {
	var harness, promptFile, cwd, home string
	var kinds []string
	var turnTimeout time.Duration
	c := &cobra.Command{
		Use:    "acp-run",
		Short:  "Experimental: run one prompt through a harness's ACP server",
		Hidden: true,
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
Experimental: platform wiring (session inbox, heartbeat) is not part of it.`,
		Example: `  citadel lane acp-run --harness agy --prompt-file task.txt`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if !d.supported() {
				return fmt.Errorf("acp-run needs Linux process containment")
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
			if promptFile == "-" {
				text, err = readBounded(cmd.InOrStdin(), acpsession.MaxPromptBytes)
			} else {
				text, err = readBoundedFile(promptFile, acpsession.MaxPromptBytes)
			}
			if err != nil {
				return fmt.Errorf("prompt is unreadable or too large")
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
			parent := cmd.Context()
			if parent == nil {
				parent = context.Background()
			}
			ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			work := acpsession.NewStaticWork(acpsession.Prompt{ID: "prompt-1", Text: text})
			sink := newJSONLaneSink(cmd.OutOrStdout())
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
	c.Flags().StringVar(&promptFile, "prompt-file", "", "File holding the prompt, or - to read it from stdin (required)")
	c.Flags().StringVar(&cwd, "cwd", "", "Working directory of the session; must be owned by you and not world-writable (default: the current directory)")
	c.Flags().StringVar(&home, "home", "", "Home directory holding the harness's seat (default: the invoking user's home)")
	c.Flags().StringSliceVar(&kinds, "allow-tool-kind", nil, "Tool kind whose permission requests are allowed (default: none; all are refused)")
	c.Flags().DurationVar(&turnTimeout, "turn-timeout", 0, "Longest a turn may run before it is cancelled (default 30m)")
	for _, f := range []string{"harness", "prompt-file"} {
		_ = c.MarkFlagRequired(f)
	}
	return c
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
