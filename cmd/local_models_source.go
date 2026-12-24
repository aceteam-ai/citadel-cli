package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/localchat"
	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
)

// findModelHost is where this user's own tools (`citadel chat`,
// local_list_models, local_chat) learn about the local model host.
//
// It is deliberately not part of status.DiscoverLocalEngines: the mesh gateway,
// the GPU queue subscription and the heartbeat read that, and running a model
// for yourself must never offer it to anyone else.
var findModelHost = func() (*localmodels.HostConnection, error) { return localmodels.FindHost(modelHostDir()) }

// newChatClient builds the `citadel chat` client. The model host needs its API
// key and may first have to load the model.
func newChatClient(choice localchat.EngineChoice, host *localmodels.HostConnection) (*localchat.Client, error) {
	client, err := localchat.NewClient(choice.Engine, choice.Port, choice.Model)
	if err != nil || choice.Engine != localmodels.HostEngineName || host == nil {
		return client, err
	}
	client.BaseURL, client.APIKey = host.BaseURL(), host.Key
	client.Prepare = func(ctx context.Context) error {
		shown := false
		err := host.WaitReady(ctx, func(st localmodels.HostStatus) {
			shown = true
			fmt.Fprintf(os.Stderr, "\r%s", loadingText(st))
		})
		if shown {
			fmt.Fprintln(os.Stderr)
		}
		return err
	}
	return client, nil
}

func loadingText(st localmodels.HostStatus) string {
	if st.ProgressPercent > 0 {
		return fmt.Sprintf("Loading %s: %d%%", st.Model, st.ProgressPercent)
	}
	return fmt.Sprintf("Loading %s: %ds", st.Model, st.LoadingSeconds)
}

// withModelHost adds the running model host to the engines a local MCP tool
// offers. A host that cannot be read is left out: the other engines still work.
func withModelHost(deps localMCPDeps, engines []gateway.ChatUpstream) ([]gateway.ChatUpstream, *localmodels.HostConnection) {
	if deps.modelHost == nil {
		return engines, nil
	}
	host, err := deps.modelHost()
	if err != nil || host == nil {
		return engines, nil
	}
	all := append([]gateway.ChatUpstream(nil), engines...)
	return append(all, gateway.ChatUpstream{Engine: localmodels.HostEngineName, Port: host.Port, Models: []string{host.Model}}), host
}
