package cmd

import (
	"context"
	"errors"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

// startDeclaredReconciler converges host-process declared sessions for the life
// of the worker (#1177). The caller must hold the single-instance worker lock.
// Cancelling ctx ends only the loop: holders live in their own scopes.
func startDeclaredReconciler(ctx context.Context, nodeDir string) {
	store, manager, err := openDeclaredManager(nodeDir)
	if errors.Is(err, declaredsession.ErrUnsupported) {
		return
	}
	if err != nil {
		Debug("declared sessions: not supervised by this worker: %v", err)
		return
	}
	go func() {
		defer store.Close()
		declaredsession.NewReconciler(manager, Log).Run(ctx)
	}()
}
