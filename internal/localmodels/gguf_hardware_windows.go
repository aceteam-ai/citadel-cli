//go:build windows

package localmodels

import "context"

func probeGGUFGPU(ctx context.Context) GGUFHardware {
	probe := ProbeWindowsGPU(ctx)
	return GGUFHardware{
		GPUFreeBytes: probe.FreeVRAMMiB << 20,
		Driver:       SelectWindowsEngineVariant(probe),
	}
}
