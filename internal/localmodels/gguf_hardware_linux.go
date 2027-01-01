//go:build linux

package localmodels

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// probeGGUFGPU uses the same free-memory counter exposed by nvidia-smi to
// report one GPU's available capacity. Model weights are not split across GPUs.
func probeGGUFGPU(ctx context.Context) GGUFHardware {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(probeCtx, "nvidia-smi",
		"--query-gpu=memory.free,driver_version", "--format=csv,noheader,nounits").Output()
	if err != nil || len(output) > 16*1024 {
		return GGUFHardware{}
	}
	var hardware GGUFHardware
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) != 2 {
			continue
		}
		free, err := strconv.ParseUint(strings.TrimSpace(fields[0]), 10, 64)
		driver := strings.TrimSpace(fields[1])
		if err != nil || free == 0 || free > 1<<20 {
			continue
		}
		if _, ok := dottedVersion(driver); !ok {
			continue
		}
		if bytes := free << 20; bytes > hardware.GPUFreeBytes {
			hardware.GPUFreeBytes = bytes
			hardware.Driver = "nvidia-" + driver
		}
	}
	return hardware
}
