// cmd/local_models_connect.go
//
// `citadel local models connect <app>`: print (and, with --write, merge) an
// OpenAI-compatible provider entry that points an agent app at the running
// model host's loopback endpoint (#2148 S10). It needs no AceTeam account and
// makes no network call: everything comes from the host's published state.
//
// modelProviderApps owns which apps get a provider entry and its shape.
//   - opencode: the same file `citadel local config opencode` writes,
//     {"provider": {"citadel-local": {"npm": "@ai-sdk/openai-compatible",
//     "name", "options": {"baseURL", "apiKey"}, "models": {id: {"name"}}}}}
//     per https://opencode.ai/docs/providers/ (custom provider). The key is
//     never copied: apiKey is opencode's {file:<path>} substitution
//     (https://opencode.ai/docs/config/), which reads the host's owner-only
//     key file when opencode starts.
//
// Other agent apps either have no OpenAI-compatible provider setting
// (Claude Code, Claude Desktop) or read the key only from an environment
// variable (Codex), so they are not written yet.
package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
	"github.com/spf13/cobra"
)

// localModelProviderName is the provider id written into the app's config.
const localModelProviderName = "citadel-local"

type modelProviderApp struct {
	name  string
	title string
	spec  func(env harnessEnv, state localmodels.HostState) (harnessSpec, error)
}

var modelProviderApps = []modelProviderApp{
	{name: "opencode", title: "opencode", spec: opencodeProviderSpec},
}

func findModelProviderApp(name string) (modelProviderApp, bool) {
	for _, a := range modelProviderApps {
		if a.name == name {
			return a, true
		}
	}
	return modelProviderApp{}, false
}

func modelProviderAppNames() []string {
	var n []string
	for _, a := range modelProviderApps {
		n = append(n, a.name)
	}
	return n
}

// opencodeProviderSpec writes into the same opencode config file the MCP
// entry uses, under "provider" instead of "mcp.servers".
func opencodeProviderSpec(env harnessEnv, state localmodels.HostState) (harnessSpec, error) {
	base, ok := findHarness("opencode")
	if !ok {
		return harnessSpec{}, errors.New("opencode harness is not registered")
	}
	// opencode's substitution ends at the first '}', and a relative path
	// would resolve against the config file's folder.
	if !filepath.IsAbs(state.KeyFile) || strings.ContainsAny(state.KeyFile, "{}\r\n") {
		return harnessSpec{}, fmt.Errorf("the model host's key file path cannot be referenced from opencode's config")
	}
	entry := map[string]any{
		"npm":  "@ai-sdk/openai-compatible",
		"name": "Citadel local models",
		"options": map[string]any{
			"baseURL": state.Endpoint(),
			"apiKey":  "{file:" + state.KeyFile + "}",
		},
		"models": map[string]any{
			state.Model: map[string]any{"name": state.Model},
		},
	}
	return harnessSpec{
		name: base.name, title: base.title, format: "json",
		jsonKeys:   []string{"provider"},
		entryName:  localModelProviderName,
		path:       base.path,
		entry:      func(string) map[string]any { return entry },
		unverified: base.unverified,
	}, nil
}

var (
	localModelsConnectWrite   bool
	localModelsConnectYes     bool
	localModelsConnectReplace bool
)

var localModelsConnectCmd = &cobra.Command{
	Use:       "connect <" + strings.Join(modelProviderAppNames(), "|") + ">",
	Short:     "Point an agent app at the running local model",
	Args:      cobra.ExactArgs(1),
	ValidArgs: modelProviderAppNames(),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runLocalModelsConnect(args[0], filepath.Join(localStateDir(), "models"), systemHarnessEnv(),
			localModelsConnectWrite, localModelsConnectYes, localModelsConnectReplace,
			cmd.InOrStdin(), cmd.OutOrStdout(), time.Now())
	},
}

func init() {
	localModelsConnectCmd.Flags().BoolVar(&localModelsConnectWrite, "write", false, "merge the provider entry into the app's config file (asks first; keeps a backup)")
	localModelsConnectCmd.Flags().BoolVarP(&localModelsConnectYes, "yes", "y", false, "with --write, do not ask")
	localModelsConnectCmd.Flags().BoolVar(&localModelsConnectReplace, "replace", false, "with --write, overwrite a different existing "+localModelProviderName+" entry (--yes alone never does)")
	localModelsCmd.AddCommand(localModelsConnectCmd)
}

func runLocalModelsConnect(name, stateDir string, env harnessEnv, write, yes, replace bool, in io.Reader, out io.Writer, now time.Time) error {
	return runLocalModelsConnectWithHostCheck(name, stateDir, env, write, yes, replace, in, out, now, worklock.IsHeldFile)
}

func runLocalModelsConnectWithHostCheck(name, stateDir string, env harnessEnv, write, yes, replace bool, in io.Reader, out io.Writer, now time.Time,
	hostHeld func(string) (bool, int)) error {
	app, ok := findModelProviderApp(name)
	if !ok {
		names := modelProviderAppNames()
		sort.Strings(names)
		if h, known := findHarness(name); known {
			return fmt.Errorf("%s has no OpenAI-compatible provider setting Citadel can write yet; apps it can connect: %s. %s can still use local models through MCP (citadel local config %s)",
				h.title, strings.Join(names, ", "), h.title, h.name)
		}
		return fmt.Errorf("unknown app %q; choose one of: %s", name, strings.Join(names, ", "))
	}
	state, err := localmodels.ReadHostState(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("no local model is running for this user; start one first, then run this command again")
	}
	if err != nil {
		return fmt.Errorf("read the model host state: %w", err)
	}
	if held, pid := hostHeld(filepath.Join(stateDir, localmodels.HostLockFileName)); !held || pid != state.PID {
		return errors.New("no local model is running for this user; start one first, then run this command again")
	}
	if state.KeyFile != filepath.Join(stateDir, localmodels.HostKeyFileName) {
		return errors.New("model host state names an unexpected key file")
	}
	if err := platform.ValidatePrivateFile(state.KeyFile); err != nil {
		return fmt.Errorf("model host key file is unsafe: %w", err)
	}
	h, err := app.spec(env, state)
	if err != nil {
		return err
	}
	path := h.path(env)
	fmt.Fprintf(out, "%s reads its model providers from:\n  %s\n", app.title, path)
	if note := h.unverified(env); note != "" {
		fmt.Fprintf(out, "  (unverified: %s)\n", note)
	}
	fmt.Fprintf(out, "\nAdd this entry:\n\n%s\n", renderBlock(h, ""))
	fmt.Fprintf(out, "Endpoint: %s\nModel: %s\nThe key stays in %s; the entry only names that file.\n", state.Endpoint(), state.Model, state.KeyFile)
	fmt.Fprintln(out, "The endpoint's port can change when the model host restarts; run this command again if the app stops connecting.")
	if !write {
		fmt.Fprintf(out, "Would write this entry to %s if you re-run with --write (a backup is kept). Then restart %s.\n", path, app.title)
		return nil
	}
	reader := bufio.NewReader(in)
	confirm := func(q string) bool {
		if yes {
			return true
		}
		fmt.Fprintf(out, "%s [y/N] ", q)
		line, _ := reader.ReadString('\n')
		line = strings.ToLower(strings.TrimSpace(line))
		return line == "y" || line == "yes"
	}
	if !confirm(fmt.Sprintf("Write this entry to %s?", path)) {
		fmt.Fprintln(out, "Nothing written.")
		return nil
	}
	refusedReplace := false
	replaceConfirm := func(q string) bool {
		if replace {
			return true
		}
		if yes {
			refusedReplace = true
			return false
		}
		return confirm(q)
	}
	written, err := mergeHarnessConfig(h, path, "", replaceConfirm, replace, now)
	switch {
	case errors.Is(err, errAlreadyConfigured):
		fmt.Fprintf(out, "%s already has this entry; nothing to change.\n", path)
		return nil
	case errors.Is(err, errWriteDeclined) && refusedReplace:
		return fmt.Errorf("%s already has a different %q entry, so nothing was written. To overwrite it, run again with --replace", path, localModelProviderName)
	case errors.Is(err, errWriteDeclined):
		fmt.Fprintln(out, "Nothing written.")
		return nil
	case err != nil:
		return err
	}
	fmt.Fprintf(out, "Wrote %s. Restart %s and pick the model %s/%s.\n", written, app.title, localModelProviderName, state.Model)
	return nil
}
