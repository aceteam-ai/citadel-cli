package cmd

import (
	"context"
	"errors"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

// startDeclaredReconciler converges host-process declared sessions for the life
// of the worker (#1177). The caller must hold the single-instance worker lock.
// Cancelling ctx ends only the loop: holders live in their own scopes.
// The result reads the last pass for the heartbeat; it is nil when this worker
// supervises no declared sessions.
func startDeclaredReconciler(ctx context.Context, nodeDir string) func() *declaredsession.Report {
	store, manager, err := openDeclaredManager(nodeDir)
	if errors.Is(err, declaredsession.ErrUnsupported) {
		return nil
	}
	if err != nil {
		Debug("declared sessions: not supervised by this worker: %v", err)
		return nil
	}
	reconciler := declaredsession.NewReconciler(manager, Log)
	go func() {
		defer store.Close()
		reconciler.Run(ctx)
	}()
	return reconciler.Latest
}
