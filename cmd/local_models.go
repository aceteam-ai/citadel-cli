package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/spf13/cobra"
)

var (
	localModelsVariant string
	localModelsAlias   string
)

var localModelsCmd = &cobra.Command{
	Use:   "models",
	Short: "Manage local models on this computer",
}

var localModelsEngineCmd = &cobra.Command{
	Use:   "engine",
	Short: "Manage the verified local model engine",
}

var localModelsEngineInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Download and verify the pinned local model engine",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		variant := localModelsVariant
		if variant == basaltVariant {
			return installLocalBasalt(cmd)
		}
		if variant == "auto" {
			variant = localmodels.SelectWindowsEngineVariant(localmodels.ProbeWindowsGPU(cmd.Context()))
		}
		if _, ok := localmodels.WindowsEngineAssets()[variant]; !ok {
			return fmt.Errorf("unknown Windows engine variant %q", variant)
		}
		root, err := localEngineRoot(platform.ConfigDir())
		if err != nil {
			return err
		}
		if err := prepareLocalEngineParent(root); err != nil {
			return err
		}
		cachePaths, err := localmodels.LoadCacheSources(localModelsCacheSettingsPath())
		if err != nil {
			return err
		}
		server, err := localmodels.InstallWindowsEngine(localmodels.WithExplicitNetworkRequest(cmd.Context()), root, variant, cachePaths...)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Verified local engine installed: %s\n", server)
		return err
	},
}

var localModelsCatalogCmd = &cobra.Command{
	Use:   "list",
	Short: "List the curated catalog of local models (offline)",
	Long: `Lists the curated local model catalog compiled into this Citadel build.
Each entry names the upstream repository, its immutable revision, the pinned
GGUF file with its size and SHA256 digest, and the model license. This command
never contacts the network and needs no AceTeam account.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		models, err := localmodels.Catalog()
		if err != nil {
			return err
		}
		for _, model := range models {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s  (%s @ %s)\n", model.Repo, model.License, model.Revision); err != nil {
				return err
			}
			for _, file := range model.Files {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "  %s  %d bytes  sha256:%s\n", file.Name, file.Size, file.SHA256); err != nil {
					return err
				}
			}
		}
		return nil
	},
}

var localModelsRunCmd = &cobra.Command{
	Use:   "run <gguf or basalt file>",
	Short: "Run an installed local model engine in the foreground",
	Long: `Runs a model with an installed engine until you press Ctrl+C. A .gguf file
uses the llama.cpp engine. A .basalt pack uses the Basalt engine, which needs an
NVIDIA Blackwell GPU (RTX 50-series).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
			return fmt.Errorf("the managed engine currently requires Windows x64")
		}
		model, err := filepath.Abs(args[0])
		if err != nil {
			return err
		}
		info, err := os.Stat(model)
		if err != nil || !info.Mode().IsRegular() || filepath.Ext(model) != ".gguf" && filepath.Ext(model) != ".basalt" {
			return fmt.Errorf("model must be an existing .gguf or .basalt file")
		}
		if filepath.Ext(model) == ".basalt" {
			return runLocalBasalt(cmd, model)
		}
		if localModelsVariant == basaltVariant {
			return fmt.Errorf("the basalt engine runs .basalt packs, not GGUF files")
		}
		alias, err := localModelAlias(model, localModelsAlias)
		if err != nil {
			return err
		}
		server, err := installedLocalEngine(cmd)
		if err != nil {
			return err
		}
		return runLocalEngine(cmd, alias, func(ctx context.Context, keyPath string, port int, ready func() error) error {
			return localmodels.RunWindowsEngine(ctx, server, model, alias, keyPath, port, cmd.ErrOrStderr(), ready)
		})
	},
}

// localModelAlias picks the served model id: the explicit --alias, else a
// name derived from the GGUF file name, never the path.
func localModelAlias(model, explicit string) (string, error) {
	if explicit != "" {
		if !localmodels.ValidModelAlias(explicit) {
			return "", fmt.Errorf("--alias may use letters, digits, '.', '_' and '-' only")
		}
		return explicit, nil
	}
	return localmodels.ModelAliasForFile(model)
}

// installedLocalEngine resolves the verified installed engine binary for the
// selected variant. It never consults PATH.
func installedLocalEngine(cmd *cobra.Command) (string, error) {
	variant := localModelsVariant
	if variant == "auto" {
		variant = localmodels.SelectWindowsEngineVariant(localmodels.ProbeWindowsGPU(cmd.Context()))
	}
	if _, ok := localmodels.WindowsEngineAssets()[variant]; !ok {
		return "", fmt.Errorf("unknown Windows engine variant %q", variant)
	}
	root, err := localEngineRoot(platform.ConfigDir())
	if err != nil {
		return "", err
	}
	if err := prepareLocalEngineParent(root); err != nil {
		return "", err
	}
	if err := platform.ValidatePrivateDir(root); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("verify private engine directory: %w", err)
	}
	server := filepath.Join(root,
		localmodels.EngineBuild+"-"+variant, "bin", "llama-server.exe")
	serverInfo, err := os.Stat(server)
	if err != nil || !serverInfo.Mode().IsRegular() {
		return "", fmt.Errorf("verified %s engine is not installed; run citadel local models engine install", variant)
	}
	return server, nil
}

// runLocalEngine gives run a private API key and a free loopback port, and
// prints the endpoint, and the served model name when it is known, once the
// engine is ready. Ctrl+C ends the engine.
func runLocalEngine(cmd *cobra.Command, served string, run func(ctx context.Context, keyPath string, port int, ready func() error) error) error {
	stateDir := filepath.Join(localStateDir(), "models")
	keyPath, err := createLocalEngineKey(stateDir)
	if err != nil {
		return err
	}
	defer os.Remove(keyPath)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()
	record := localmodels.EngineRecord{Port: port, KeyFile: keyPath, Model: served}
	defer func() { _ = localmodels.RemoveEngineRecord(stateDir, record) }()
	return run(ctx, keyPath, port, func() error {
		modelLine := ""
		if served != "" {
			// Published only once the engine answers, so local_list_models
			// and local_chat never see an engine that is still loading. They
			// match the engine by its served model name, so an engine whose
			// name is not known is not published.
			if err := localmodels.WriteEngineRecord(stateDir, record); err != nil {
				return fmt.Errorf("publish local engine for local tools: %w", err)
			}
			modelLine = "Model: " + served + "\n"
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(),
			"Local model endpoint: http://127.0.0.1:%d/v1\n%sAPI key file: %s\nPress Ctrl+C to stop.\n",
			port, modelLine, keyPath)
		return err
	})
}

func localEngineRoot(configDir string) (string, error) {
	if !filepath.IsAbs(configDir) {
		return "", fmt.Errorf("local engine config directory must be absolute")
	}
	return filepath.Join(configDir, "engines", "llama.cpp"), nil
}

func prepareLocalEngineParent(root string) error {
	configDir := filepath.Dir(filepath.Dir(root))
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return fmt.Errorf("create local config directory: %w", err)
	}
	if err := platform.ValidateSettingsParent(configDir); err != nil {
		return fmt.Errorf("verify local config directory: %w", err)
	}
	if err := platform.EnsurePrivateDir(filepath.Dir(root)); err != nil {
		return fmt.Errorf("secure engine parent directory: %w", err)
	}
	return nil
}

func createLocalEngineKey(stateDir string) (string, error) {
	if !filepath.IsAbs(stateDir) {
		return "", fmt.Errorf("local model state directory must be absolute")
	}
	if err := platform.EnsurePrivateDir(filepath.Dir(stateDir)); err != nil {
		return "", fmt.Errorf("secure local state directory: %w", err)
	}
	if err := platform.EnsurePrivateDir(stateDir); err != nil {
		return "", fmt.Errorf("secure local model state directory: %w", err)
	}
	key, err := os.CreateTemp(stateDir, "engine-key-")
	if err != nil {
		return "", err
	}
	path := key.Name()
	cleanup := func(err error) (string, error) {
		_ = key.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := platform.SecurePrivateFile(path); err != nil {
		return cleanup(fmt.Errorf("secure local engine key: %w", err))
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return cleanup(err)
	}
	if _, err := fmt.Fprintln(key, hex.EncodeToString(random[:])); err != nil {
		return cleanup(err)
	}
	if err := key.Close(); err != nil {
		return cleanup(err)
	}
	return path, nil
}

func init() {
	localModelsEngineInstallCmd.Flags().StringVar(&localModelsVariant, "variant", "auto",
		"engine variant: auto, cuda-13.5, cuda-12.4, vulkan, cpu, or basalt (RTX 50-series)")
	localModelsEngineCmd.AddCommand(localModelsEngineInstallCmd)
	localModelsRunCmd.Flags().StringVar(&localModelsVariant, "variant", "auto",
		"installed engine variant: auto, cuda-13.5, cuda-12.4, vulkan, or cpu")
	localModelsRunCmd.Flags().StringVar(&localModelsAlias, "alias", "",
		"model name to serve, GGUF files only (default: derived from the file name)")
	localModelsCmd.AddCommand(localModelsEngineCmd)
	localModelsCmd.AddCommand(localModelsCatalogCmd)
	localModelsCmd.AddCommand(localModelsRunCmd)
	localCmd.AddCommand(localModelsCmd)
}
