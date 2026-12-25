package cmd

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/services"
	"github.com/spf13/cobra"
)

var localModelsPullCmd = &cobra.Command{
	Use:   "pull <Hugging Face repository> <GGUF quantization>",
	Short: "Download and verify one GGUF quantization",
	Long:  "Download a GGUF quantization on request. Press Ctrl+C to pause; run the same command to resume.",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		ref, err := localmodels.ParseHFModelRef(args[0])
		if err != nil {
			return err
		}
		home, err := platform.UserHomeDir()
		if err != nil {
			return fmt.Errorf("find model cache home: %w", err)
		}
		root := filepath.Join(home, "citadel-cache", services.LlamaCppCacheDirName)
		cachePaths, err := localmodels.LoadCacheSources(localModelsCacheSettingsPath())
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		result, err := localmodels.DownloadGGUF(localmodels.WithExplicitNetworkRequest(ctx), root, ref, args[1], cachePaths...)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Verified %s at %s:\n", ref.Repo, result.Commit); err != nil {
			return err
		}
		for _, filename := range result.Files {
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), filename); err != nil {
				return err
			}
		}
		return nil
	},
}

func init() {
	localModelsCmd.AddCommand(localModelsPullCmd)
}
