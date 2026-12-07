//go:build !linux

package cmd

func processOwnerUID(int) (uint32, bool) { return 0, false }
