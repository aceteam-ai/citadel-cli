package cmd

import (
	"fmt"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/spf13/cobra"
)

func localModelsCacheSettingsPath() string {
	return filepath.Join(localStateDir(), "models", "cache-sources.json")
}

var localModelsCacheCmd = &cobra.Command{
	Use:   "cache",
	Short: "Manage local model download cache paths",
}

var localModelsCacheAddCmd = &cobra.Command{
	Use:   "add <path>",
	Short: "Try this local cache path before downloading model files",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := localmodels.AddCacheSource(localModelsCacheSettingsPath(), args[0]); err != nil {
			return err
		}
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "Local model cache source added.")
		return err
	},
}

var localModelsCacheListCmd = &cobra.Command{
	Use:   "list",
	Short: "List local model cache paths in search order",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		paths, err := localmodels.LoadCacheSources(localModelsCacheSettingsPath())
		if err != nil {
			return err
		}
		for _, path := range paths {
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), path); err != nil {
				return err
			}
		}
		return nil
	},
}

func init() {
	localModelsCacheCmd.AddCommand(localModelsCacheAddCmd, localModelsCacheListCmd)
	localModelsCmd.AddCommand(localModelsCacheCmd)
}
