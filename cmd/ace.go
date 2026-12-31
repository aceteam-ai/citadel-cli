package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/agentsprobe"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// aceSessionName is the declared session Ace runs as. It is also the lease
// name the session registers, through ACETEAM_SESSION_NAME.
const aceSessionName = "ace"

// aceHarness is one harness Ace can run on. Ace is configuration, not a
// harness of its own: the same session runs on whichever of these is chosen.
type aceHarness struct {
	// Flag is the --harness value and the agentsprobe vendor name.
	Flag string
	// Declared is the sessions.yaml harness value.
	Declared string
	// Binary is the command the declaration starts.
	Binary string
}

// aceHarnesses is ordered: when several are signed in, the first wins.
var aceHarnesses = []aceHarness{
	{Flag: "claude", Declared: "claude-code", Binary: "claude"},
	{Flag: "codex", Declared: "codex", Binary: "codex"},
	{Flag: "opencode", Declared: "other", Binary: "opencode"},
}

func aceHarnessByFlag(flag string) (aceHarness, bool) {
	for _, h := range aceHarnesses {
		if h.Flag == flag {
			return h, true
		}
	}
	return aceHarness{}, false
}

func aceHarnessNames() string {
	names := make([]string, 0, len(aceHarnesses))
	for _, h := range aceHarnesses {
		names = append(names, h.Flag)
	}
	return strings.Join(names, ", ")
}

// selectAceHarness decides which harness Ace runs on, from the probe of this
// node's installed and signed-in vendor CLIs. An explicit choice wins when that
// harness is installed and not known to be signed out (a sign-in the probe
// cannot verify is allowed, with a note). Without one, only a harness whose
// sign-in the probe found is chosen, in aceHarnesses order, and the note names
// the others. The returned note is for the operator and carries no secret.
func selectAceHarness(agents []agentsprobe.VendorAgent, explicit string) (aceHarness, string, error) {
	byName := map[string]agentsprobe.VendorAgent{}
	for _, a := range agents {
		byName[a.Name] = a
	}
	if explicit != "" {
		h, ok := aceHarnessByFlag(explicit)
		if !ok {
			return aceHarness{}, "", fmt.Errorf("unsupported harness %q; choose one of %s", explicit, aceHarnessNames())
		}
		agent := byName[h.Flag]
		switch {
		case !agent.Installed:
			return aceHarness{}, "", fmt.Errorf("harness %s is not installed on this node", h.Flag)
		case agent.Authed == agentsprobe.AuthStateNo:
			return aceHarness{}, "", fmt.Errorf("harness %s is not signed in on this node; sign in to it first", h.Flag)
		case agent.Authed == agentsprobe.AuthStateAuthed:
			return h, fmt.Sprintf("using %s (chosen with --harness)", h.Flag), nil
		default:
			return h, fmt.Sprintf("using %s (chosen with --harness; its sign-in could not be verified)", h.Flag), nil
		}
	}
	var signedIn []aceHarness
	for _, h := range aceHarnesses {
		if agent := byName[h.Flag]; agent.Installed && agent.Authed == agentsprobe.AuthStateAuthed {
			signedIn = append(signedIn, h)
		}
	}
	switch len(signedIn) {
	case 0:
		return aceHarness{}, "", fmt.Errorf("no signed-in supported harness on this node (%s); install one and sign in, or pass --harness for one whose sign-in cannot be verified", aceHarnessNames())
	case 1:
		return signedIn[0], fmt.Sprintf("using %s, the signed-in harness on this node", signedIn[0].Flag), nil
	}
	others := make([]string, 0, len(signedIn)-1)
	for _, h := range signedIn[1:] {
		others = append(others, h.Flag)
	}
	return signedIn[0], fmt.Sprintf("using %s; also signed in: %s (pass --harness to choose)", signedIn[0].Flag, strings.Join(others, ", ")), nil
}

// aceDeclarationEntry is the sessions.yaml entry for Ace. Only the keys Ace
// sets are written; the rest take the declared-session defaults, including
// aceteam.register, which registers the session's lease.
type aceDeclarationEntry struct {
	Name    string            `yaml:"name"`
	Harness string            `yaml:"harness"`
	Command []string          `yaml:"command"`
	Cwd     string            `yaml:"cwd"`
	Env     map[string]string `yaml:"env"`
	AceTeam struct {
		Register bool `yaml:"register"`
	} `yaml:"aceteam"`
}

func aceDeclaration(h aceHarness, cwd string) ([]byte, error) {
	entry := aceDeclarationEntry{
		Name:    aceSessionName,
		Harness: h.Declared,
		Command: []string{h.Binary},
		Cwd:     cwd,
		// The lease name only. No key or token is ever placed here.
		Env: map[string]string{"ACETEAM_SESSION_NAME": aceSessionName},
	}
	entry.AceTeam.Register = true
	return yaml.Marshal(entry)
}

// aceHarnessOfDeclaration maps an existing ace declaration back to the harness
// it runs, by its command. ok is false for a hand-written declaration that
// runs something else.
func aceHarnessOfDeclaration(d declaredsession.Declaration) (aceHarness, bool) {
	if len(d.Command) == 0 {
		return aceHarness{}, false
	}
	base := filepath.Base(d.Command[0])
	for _, h := range aceHarnesses {
		if h.Binary == base && h.Declared == d.Harness {
			return h, true
		}
	}
	return aceHarness{}, false
}

type aceDeps struct {
	probe       func(context.Context) []agentsprobe.VendorAgent
	openStore   func(string) (*declaredsession.Store, error)
	openManager declaredManagerFactory
	homeDir     func() (string, error)
}

func nativeAceDeps() aceDeps {
	return aceDeps{
		// Declared sessions run as the invoking, unprivileged user, so the
		// probe inspects that user's own HOME and PATH.
		probe: func(ctx context.Context) []agentsprobe.VendorAgent {
			return agentsprobe.Probe(ctx, agentsprobe.Options{})
		},
		openStore:   declaredsession.OpenStore,
		openManager: nativeDeclaredManager,
		homeDir:     platform.UserHomeDir,
	}
}

func newAceCommand(deps aceDeps) *cobra.Command {
	var harness, nodeDir, cwd string
	command := &cobra.Command{
		Use:   "ace",
		Short: "Declare and start the Ace session on this node (Linux, declared sessions)",
		Long: `Declare and start the declared session named "ace" on a supported harness.

The harness is claude, codex or opencode. Without --harness, the harness that is
installed and signed in on this node is used; when several are, the first of
claude, codex, opencode is chosen and the others are named. The session runs
with ACETEAM_SESSION_NAME=ace and registers its lease. No key is stored or
printed.

An existing "ace" declaration is started as it is; it is never rewritten.`,
		Args:             cobra.NoArgs,
		PersistentPreRun: declaredLocalOnly,
		SilenceUsage:     true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAce(cmd, deps, harness, nodeDir, cwd)
		},
	}
	command.Flags().StringVar(&harness, "harness", "", "Harness to run Ace on: claude, codex or opencode (default: the signed-in one)")
	command.Flags().StringVar(&nodeDir, "node-config-dir", "", "Existing node configuration directory (defaults to this node's configuration)")
	command.Flags().StringVar(&cwd, "cwd", "", "Absolute working directory for a new Ace declaration (default: your home directory)")
	return command
}

func runAce(cmd *cobra.Command, deps aceDeps, harness, nodeDir, cwd string) error {
	if harness != "" {
		if _, ok := aceHarnessByFlag(harness); !ok {
			return fmt.Errorf("unsupported harness %q; choose one of %s", harness, aceHarnessNames())
		}
	}
	selected, err := selectedDeclaredNodeDir(cmd, nodeDir)
	if err != nil {
		return err
	}
	store, err := deps.openStore(selected)
	if err != nil {
		return err
	}
	snapshot, err := store.LoadConfig()
	if err != nil {
		return errors.Join(fmt.Errorf("sessions.yaml does not load: %w", err), store.Close())
	}
	stderr := cmd.ErrOrStderr()
	if existing, ok := snapshot.Lookup(aceSessionName); ok {
		closeErr := store.Close()
		if closeErr != nil {
			return closeErr
		}
		declared, known := aceHarnessOfDeclaration(existing)
		if harness != "" && (!known || declared.Flag != harness) {
			return fmt.Errorf("the %q session is already declared on another harness; edit sessions.yaml to change it", aceSessionName)
		}
		if cwd != "" {
			return fmt.Errorf("the %q session is already declared; --cwd applies only to a new declaration", aceSessionName)
		}
		if known {
			fmt.Fprintf(stderr, "ace: starting the existing declaration on %s\n", declared.Flag)
		} else {
			fmt.Fprintln(stderr, "ace: starting the existing declaration")
		}
	} else {
		probeCtx, probeCancel := context.WithTimeout(cmd.Context(), agentsProbeTimeout)
		agents := deps.probe(probeCtx)
		probeCancel()
		chosen, note, selErr := selectAceHarness(agents, harness)
		if selErr != nil {
			return errors.Join(selErr, store.Close())
		}
		resolvedHome := cwd == ""
		if resolvedHome {
			if cwd, err = deps.homeDir(); err != nil {
				return errors.Join(errors.New("cannot resolve your home directory; pass --cwd"), store.Close())
			}
		}
		if !filepath.IsAbs(cwd) {
			if resolvedHome {
				return errors.Join(errors.New("resolved home directory is not absolute; pass --cwd"), store.Close())
			}
			return errors.Join(errors.New("--cwd must be an absolute path"), store.Close())
		}
		entry, encErr := aceDeclaration(chosen, cwd)
		if encErr != nil {
			return errors.Join(encErr, store.Close())
		}
		if _, err := store.AddDeclaration(entry); err != nil {
			return errors.Join(fmt.Errorf("cannot declare the %q session: %w", aceSessionName, err), store.Close())
		}
		if err := store.Close(); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "ace: %s; declared the %q session\n", note, aceSessionName)
	}
	manager, closeManager, err := deps.openManager(selected)
	if err != nil {
		return err
	}
	// This bounds the operator's wait only, as in citadel sessions start.
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	status, startErr := manager.Start(ctx, aceSessionName)
	if status.Classification == "recovery_incomplete" {
		startErr = errors.Join(startErr, errors.New("session recovery is incomplete; use citadel sessions stop, then citadel sessions start with the same session name and node-config-dir selection"))
	}
	writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(status)
	return errors.Join(startErr, writeErr, closeManager())
}

func init() {
	rootCmd.AddCommand(newAceCommand(nativeAceDeps()))
}
