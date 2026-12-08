//go:build !linux && !darwin

package sessiontranscript

// NativeOwner is unavailable on this platform; transcripts are read only on
// Linux and macOS.
func NativeOwner() (string, int, error) { return "", 0, ErrUnavailable }
