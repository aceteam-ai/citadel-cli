package cmd

import (
	"fmt"
	"path/filepath"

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

func init() {
	localModelsEngineInstallCmd.Flags().StringVar(&localModelsVariant, "variant", "auto",
		"engine variant: auto, cuda-13.5, cuda-12.4, vulkan, or cpu")
	localModelsEngineCmd.AddCommand(localModelsEngineInstallCmd)
	localModelsCmd.AddCommand(localModelsEngineCmd)
	localCmd.AddCommand(localModelsCmd)
}
