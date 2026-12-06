//go:build unix && !linux

package acpsession

func runPdeathParent() bool { return false }
