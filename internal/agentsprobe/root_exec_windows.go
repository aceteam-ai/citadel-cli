//go:build windows

package agentsprobe

// Windows has no root uid and no privilege drop here; see exec_hardening_windows.go.
func resolveForRootExec(path string) (string, string) { return path, "" }
