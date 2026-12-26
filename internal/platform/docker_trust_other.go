//go:build !windows

package platform

func trustedWindowsDockerExecutable(string) bool { return false }
