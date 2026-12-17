package localmodels

import (
	"fmt"
	"testing"
)

func qwenFitHeaders(expertBytes uint64, download uint64) []GGUFHeader {
	model := GGUFHeader{Architecture: "qwen4exp", ContextLength: 131072, FileSize: download, Path: "model.gguf"}
	model.Tensors = append(model.Tensors, GGUFTensor{Name: "output.weight", Bytes: 2_600_000_000})
	for layer := 0; layer < 41; layer++ {
		model.Tensors = append(model.Tensors, GGUFTensor{Name: fmt.Sprintf("blk.%d.ffn_gate_exps.weight", layer), Bytes: expertBytes})
	}
	model.Tensors = append(model.Tensors, GGUFTensor{Name: "per_layer_token_embd.weight", Bytes: 11_520_000_000})
	projector := GGUFHeader{Architecture: "clip", FileSize: 900_000_000, Path: "vision/mmproj-F16.gguf",
		Tensors: []GGUFTensor{{Name: "v.patch_embd.weight", Bytes: 900_000_000}}}
	return []GGUFHeader{model, projector}
}

func TestPlanGGUFFitUsesExpertsAndLazyTable(t *testing.T) {
	headers := qwenFitHeaders(504_878_048, 35_200_000_000)
	for _, ram := range []uint64{22_000_000_000, 52_000_000_000, 115_000_000_000} {
		t.Run(fmt.Sprintf("ram-%d", ram), func(t *testing.T) {
			plan, err := PlanGGUFFit(headers, GGUFHardware{
				GPUFreeBytes: 24_500_000_000, RAMFreeBytes: ram, DiskFreeBytes: 100_000_000_000,
				Driver: "cuda-12.4",
			}, 32768, true)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Tier != "Fast" || len(plan.ExpertLayersOnCPU) != 7 ||
				plan.LazyDiskBytes != 11_520_000_000 || plan.ContextTokens != 32768 {
				t.Fatalf("wrong 24 GB fit plan: %+v", plan)
			}
		})
	}
}

func TestPlanGGUFFitRejectsQ8On32GBButOffersItOn64GB(t *testing.T) {
	headers := qwenFitHeaders(855_609_756, 60_000_000_000)
	hardware := GGUFHardware{GPUFreeBytes: 24_500_000_000, RAMFreeBytes: 22_000_000_000,
		DiskFreeBytes: 150_000_000_000, Driver: "cuda-12.4"}
	if _, err := PlanGGUFFit(headers, hardware, 32768, true); err == nil {
		t.Fatal("Q8 plan ignored system RAM reserve")
	}
	hardware.RAMFreeBytes = 52_000_000_000
	plan, err := PlanGGUFFit(headers, hardware, 32768, true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Tier != "Good" || len(plan.ExpertLayersOnCPU) != 21 {
		t.Fatalf("wrong Q8 fit plan: %+v", plan)
	}
}

func TestPlanGGUFFitRefusesInsufficientDiskAndContext(t *testing.T) {
	headers := qwenFitHeaders(504_878_048, 35_200_000_000)
	hardware := GGUFHardware{GPUFreeBytes: 24_500_000_000, RAMFreeBytes: 52_000_000_000,
		DiskFreeBytes: 36_000_000_000, Driver: "cuda-12.4"}
	if _, err := PlanGGUFFit(headers, hardware, 32768, true); err == nil {
		t.Fatal("disk reserve was ignored")
	}
	hardware.DiskFreeBytes = 100_000_000_000
	if _, err := PlanGGUFFit(headers, hardware, 262144, true); err == nil {
		t.Fatal("GGUF context maximum was ignored")
	}
}

func TestPlanGGUFFitRefusesUnverifiedArchitecture(t *testing.T) {
	headers := []GGUFHeader{{Architecture: "unknown", FileSize: 10_000_000_000,
		Tensors: []GGUFTensor{{Name: "weight", Bytes: 1_000_000_000}}}}
	hardware := GGUFHardware{GPUFreeBytes: 24_500_000_000, RAMFreeBytes: 52_000_000_000,
		DiskFreeBytes: 100_000_000_000, Driver: "cuda-12.4"}
	if _, err := PlanGGUFFit(headers, hardware, 32768, false); err == nil {
		t.Fatal("unverified architecture received a fit recommendation")
	}
}
