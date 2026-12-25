package localmodels

import (
	"context"
	"fmt"
)

type explicitNetworkRequestKey struct{}

// WithExplicitNetworkRequest marks a single user or local MCP action that may
// fetch model metadata, model files, or a pinned engine archive. Callers must
// create this context at the action handler, never in a background poller.
func WithExplicitNetworkRequest(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, explicitNetworkRequestKey{}, true)
}

func requireExplicitNetworkRequest(ctx context.Context) error {
	if ctx == nil || ctx.Value(explicitNetworkRequestKey{}) != true {
		return fmt.Errorf("local model network access requires an explicit request")
	}
	return nil
}
