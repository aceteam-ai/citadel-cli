//go:build !linux

package status

func nativeHostMemoryProbes() hostMemoryProbes { return hostMemoryProbes{} }
