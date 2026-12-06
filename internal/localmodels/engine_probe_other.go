//go:build !windows

package localmodels

import "context"

func ProbeWindowsGPU(context.Context) WindowsGPUProbe { return WindowsGPUProbe{} }
