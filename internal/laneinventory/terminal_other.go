//go:build !linux

package laneinventory

import "context"

// Other platforms keep the process reader's own terminal lookup. On macOS the
// pinned reader has none, so every pane stays unmatched (documented refusal).
func nativeTerminalLookup(string, string) (func(int32) func(context.Context) (string, error), error) {
	return nil, nil
}
