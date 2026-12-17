//go:build windows

package localmodels

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

var getSystemDirectory = syscall.NewLazyDLL("kernel32.dll").NewProc("GetSystemDirectoryW")

func windowsSystemDirectory() string {
	buffer := make([]uint16, 32768)
	length, _, _ := getSystemDirectory.Call(uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
	if length == 0 || length >= uintptr(len(buffer)) {
		return ""
	}
	return syscall.UTF16ToString(buffer[:length])
}

// ProbeWindowsGPU reads only the standard Windows locations for the NVIDIA
// probe and Vulkan loader. It never executes a program found through PATH.
func ProbeWindowsGPU(ctx context.Context) WindowsGPUProbe {
	systemDir := windowsSystemDirectory()
	if systemDir == "" {
		return WindowsGPUProbe{}
	}
	probe := WindowsGPUProbe{}
	if _, err := os.Stat(filepath.Join(systemDir, "vulkan-1.dll")); err == nil {
		probe.VulkanAvailable = true
	}
	for _, candidate := range []string{
		filepath.Join(systemDir, "nvidia-smi.exe"),
		`C:\Program Files\NVIDIA Corporation\NVSMI\nvidia-smi.exe`,
	} {
		if _, err := os.Stat(candidate); err != nil {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		output, err := exec.CommandContext(probeCtx, candidate,
			"--query-gpu=driver_version,compute_cap,memory.free", "--format=csv,noheader,nounits").Output()
		cancel()
		if err != nil {
			continue
		}
		return ParseWindowsNVIDIAProbe(string(output), probe.VulkanAvailable)
	}
	return probe
}
