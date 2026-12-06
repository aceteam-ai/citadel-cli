//go:build !linux

package lanerun

// NewLauncher reports that process containment is only implemented on Linux.
func NewLauncher() (Launcher, error) {
	return nil, refuse(ReasonUnsupportedPlatform, "lane runs need Linux process containment")
}

// PlatformSupported is false off Linux.
func PlatformSupported() bool { return false }

func resolveBinary(string, string) (string, bool) { return "", false }

func describeBinary(string, string) string { return "unsupported platform" }
