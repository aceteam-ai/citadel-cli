//go:build windows

package doctext

func platformFakeChild(string) (int, bool) { return 0, false }
