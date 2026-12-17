//go:build !windows

package localmodels

import "context"

func probeGGUFGPU(context.Context) GGUFHardware { return GGUFHardware{} }
