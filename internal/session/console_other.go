//go:build !windows

package session

// probeConsole reports that this platform has no console session model.
func probeConsole() (ConsoleState, bool) { return ConsoleState{}, false }
