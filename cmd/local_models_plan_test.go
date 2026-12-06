package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
)

func TestLocalModelsPlanRegisteredCommandUsesPinnedPlanner(t *testing.T) {
	command, _, err := rootCmd.Find([]string{"local", "models", "plan", "example/model-GGUF", "Q4_K_M"})
	if err != nil || command != localModelsPlanCmd {
		t.Fatalf("local models plan resolved to %v, %v", command, err)
	}
	oldHardware, oldPlan := localModelsHardwareFn, localModelsPlanFn
	t.Cleanup(func() { localModelsHardwareFn, localModelsPlanFn = oldHardware, oldPlan; command.SetOut(nil) })
	localModelsHardwareFn = func(context.Context, string) (localmodels.GGUFHardware, error) {
		return localmodels.GGUFHardware{GPUFreeBytes: 24_500_000_000, RAMFreeBytes: 22_000_000_000,
			DiskFreeBytes: 100_000_000_000, Driver: "cuda-12.4"}, nil
	}
	localModelsPlanFn = func(_ context.Context, ref localmodels.HFModelRef, quant string,
		hardware localmodels.GGUFHardware, tokens uint64, images bool) (localmodels.HFModelFitPlan, error) {
		if ref.Repo != "example/model-GGUF" || quant != "Q4_K_M" ||
			hardware.GPUFreeBytes != 24_500_000_000 || tokens != 32768 || !images {
			t.Fatalf("registered planner received wrong inputs: %+v %s %+v %d %v", ref, quant, hardware, tokens, images)
		}
		return localmodels.HFModelFitPlan{Repository: ref.Repo, Commit: strings.Repeat("a", 40),
			Fit: localmodels.GGUFFit{Tier: "Fast", ContextTokens: tokens, ExpertLayersOnCPU: []int{0, 1}}}, nil
	}
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.RunE(command, []string{"example/model-GGUF", "Q4_K_M"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Fit: Fast") || !strings.Contains(output.String(), "Context: 32768 tokens") {
		t.Fatalf("registered plan output = %q", output.String())
	}
}
