//go:build !linux

package cirunner

func hookFactsNonblockFlag() int { return 0 }
