package localmodels

import (
	"context"
	"fmt"

	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/mem"
)

// DetectGGUFHardware reads current free resources for an explicit plan call.
func DetectGGUFHardware(ctx context.Context, existingPath string) (GGUFHardware, error) {
	ram, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return GGUFHardware{}, fmt.Errorf("read available system RAM: %w", err)
	}
	if ram == nil {
		return GGUFHardware{}, fmt.Errorf("available system RAM is unavailable")
	}
	storage, err := disk.UsageWithContext(ctx, existingPath)
	if err != nil {
		return GGUFHardware{}, fmt.Errorf("read available model disk: %w", err)
	}
	if storage == nil {
		return GGUFHardware{}, fmt.Errorf("available model disk is unavailable")
	}
	hardware := probeGGUFGPU(ctx)
	hardware.RAMFreeBytes = ram.Available
	hardware.DiskFreeBytes = storage.Free
	return hardware, nil
}
