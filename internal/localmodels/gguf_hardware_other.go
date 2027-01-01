//go:build !windows && !linux

package localmodels

import "context"

func probeGGUFGPU(context.Context) GGUFHardware { return GGUFHardware{} }
