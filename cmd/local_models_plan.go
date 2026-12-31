package cmd

import (
	"fmt"
	"math"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/spf13/cobra"
)

var (
	localModelsPlanContext    uint64 = 32768
	localModelsPlanImages            = true
	localModelsPlanGPUFreeMiB uint64
	localModelsPlanDriver     string
	localModelsPlanFn         = localmodels.PlanHFGGUF
	localModelsHardwareFn     = localmodels.DetectGGUFHardware
)

var localModelsPlanCmd = &cobra.Command{
	Use:   "plan <Hugging Face repository> <GGUF quantization>",
	Short: "Estimate a pinned GGUF model's local fit without downloading weights",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		ref, err := localmodels.ParseHFModelRef(args[0])
		if err != nil {
			return err
		}
		home, err := platform.UserHomeDir()
		if err != nil {
			return fmt.Errorf("find model disk: %w", err)
		}
		hardware, err := localModelsHardwareFn(cmd.Context(), home)
		if err != nil {
			return err
		}
		if localModelsPlanGPUFreeMiB > 0 {
			if localModelsPlanGPUFreeMiB > math.MaxUint64>>20 {
				return fmt.Errorf("GPU capacity override is too large")
			}
			hardware.GPUFreeBytes = localModelsPlanGPUFreeMiB << 20
		}
		if localModelsPlanDriver != "" {
			hardware.Driver = localModelsPlanDriver
		}
		if hardware.GPUFreeBytes == 0 || hardware.Driver == "" {
			return fmt.Errorf("GPU free memory is unavailable; supply --gpu-free-mib and --driver for an advisory plan")
		}
		source := "measured"
		if localModelsPlanGPUFreeMiB > 0 || localModelsPlanDriver != "" {
			source = "operator supplied, advisory"
		}
		plan, err := localModelsPlanFn(localmodels.WithExplicitNetworkRequest(cmd.Context()), ref, args[1], hardware, localModelsPlanContext, localModelsPlanImages)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(),
			"Model: %s at %s\nQuantization: %s\nDriver: %s\nHardware: %s\nFit: %s\nContext: %d tokens\nGPU weights: %.2f GB\nCPU expert layers: %v\nRAM expert weights: %.2f GB\nLazy disk table: %.2f GB\nDownload: %.2f GB\n",
			plan.Repository, plan.Commit, args[1], hardware.Driver, source, plan.Fit.Tier, plan.Fit.ContextTokens,
			float64(plan.Fit.GPUWeightBytes)/1e9, plan.Fit.ExpertLayersOnCPU,
			float64(plan.Fit.RAMWeightBytes)/1e9, float64(plan.Fit.LazyDiskBytes)/1e9,
			float64(plan.Fit.DownloadBytes)/1e9)
		if err != nil {
			return err
		}
		for _, file := range plan.Files {
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), "File:", file.Path); err != nil {
				return err
			}
		}
		return nil
	},
}

func init() {
	localModelsPlanCmd.Flags().Uint64Var(&localModelsPlanContext, "context", 32768, "Explicit context length in tokens")
	localModelsPlanCmd.Flags().BoolVar(&localModelsPlanImages, "images", true, "Include the vision projector in VRAM")
	localModelsPlanCmd.Flags().Uint64Var(&localModelsPlanGPUFreeMiB, "gpu-free-mib", 0, "Override detected free GPU memory for an advisory plan")
	localModelsPlanCmd.Flags().StringVar(&localModelsPlanDriver, "driver", "", "Override detected engine driver for an advisory plan")
	localModelsCmd.AddCommand(localModelsPlanCmd)
}
