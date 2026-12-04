package cmd

import (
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

var localModelsVariant string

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
		if variant == "auto" {
			variant = localmodels.SelectWindowsEngineVariant(localmodels.ProbeWindowsGPU(cmd.Context()))
		}
		root := filepath.Join(platform.ConfigDir(), "engines", "llama.cpp")
		server, err := localmodels.InstallWindowsEngine(cmd.Context(), root, variant)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Verified local engine installed: %s\n", server)
		return err
	},
}

var localModelsRunCmd = &cobra.Command{
	Use:   "run <gguf file>",
	Short: "Run an installed local model engine in the foreground",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
			return fmt.Errorf("the managed engine currently requires Windows x64")
		}
		model, err := filepath.Abs(args[0])
		if err != nil {
			return err
		}
		info, err := os.Stat(model)
		if err != nil || !info.Mode().IsRegular() || filepath.Ext(model) != ".gguf" {
			return fmt.Errorf("model must be an existing GGUF file")
		}
		variant := localModelsVariant
		if variant == "auto" {
			variant = localmodels.SelectWindowsEngineVariant(localmodels.ProbeWindowsGPU(cmd.Context()))
		}
		server := filepath.Join(platform.ConfigDir(), "engines", "llama.cpp",
			localmodels.EngineBuild+"-"+variant, "bin", "llama-server.exe")
		serverInfo, err := os.Stat(server)
		if err != nil || !serverInfo.Mode().IsRegular() {
			return fmt.Errorf("verified %s engine is not installed; run citadel local models engine install", variant)
		}
		stateDir := filepath.Join(localStateDir(), "models")
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			return err
		}
		key, err := os.CreateTemp(stateDir, "engine-key-")
		if err != nil {
			return err
		}
		defer os.Remove(key.Name())
		var random [32]byte
		if _, err := rand.Read(random[:]); err != nil {
			key.Close()
			return err
		}
		if _, err := fmt.Fprintln(key, hex.EncodeToString(random[:])); err != nil {
			key.Close()
			return err
		}
		if err := key.Close(); err != nil {
			return err
		}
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
		return localmodels.RunWindowsEngine(ctx, server, model, key.Name(), port, cmd.ErrOrStderr(),
			func() error {
				_, err := fmt.Fprintf(cmd.OutOrStdout(),
					"Local model endpoint: http://127.0.0.1:%d/v1\nAPI key file: %s\nPress Ctrl+C to stop.\n", port, key.Name())
				return err
			})
	},
}

func init() {
	localModelsEngineInstallCmd.Flags().StringVar(&localModelsVariant, "variant", "auto",
		"engine variant: auto, cuda-13.5, cuda-12.4, vulkan, or cpu")
	localModelsEngineCmd.AddCommand(localModelsEngineInstallCmd)
	localModelsRunCmd.Flags().StringVar(&localModelsVariant, "variant", "auto",
		"installed engine variant: auto, cuda-13.5, cuda-12.4, vulkan, or cpu")
	localModelsCmd.AddCommand(localModelsEngineCmd)
	localModelsCmd.AddCommand(localModelsRunCmd)
	localCmd.AddCommand(localModelsCmd)
}
