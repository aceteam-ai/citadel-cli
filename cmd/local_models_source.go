package cmd

import (
	"context"
	"errors"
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
var findModelHost modelHostFinder = func() (*localmodels.HostConnection, error) { return localmodels.FindHost(modelHostDir()) }

type modelHostFinder func() (*localmodels.HostConnection, error)

// currentModelHost finds the host that serves model right now. A connection
// must not be kept between requests: once its host stops, another account can
// listen on the same port and would receive the API key and the messages.
func currentModelHost(find modelHostFinder, model string) (*localmodels.HostConnection, error) {
	host, err := find()
	if err != nil {
		return nil, err
	}
	if host == nil {
		return nil, errors.New("the local model host is not running; start it with 'citadel local models start <gguf file>'")
	}
	if host.Model != model {
		return nil, fmt.Errorf("the local model host now serves %s, not %s", host.Model, model)
	}
	return host, nil
}

// readyModelHost waits for the model to load, then finds the host again,
// because it can stop during a long load.
func readyModelHost(ctx context.Context, find modelHostFinder, model string,
	report func(localmodels.HostStatus)) (*localmodels.HostConnection, error) {
	host, err := currentModelHost(find, model)
	if err != nil {
		return nil, err
	}
	if err := host.WaitReady(ctx, report); err != nil {
		return nil, err
	}
	now, err := currentModelHost(find, model)
	if err != nil {
		return nil, err
	}
	if now.HostState != host.HostState {
		return nil, errors.New("the local model host restarted while the model was loading; try again")
	}
	return now, nil
}

// newChatClient builds the `citadel chat` client. The model host needs its API
// key and may first have to load the model.
func newChatClient(choice localchat.EngineChoice) (*localchat.Client, error) {
	client, err := localchat.NewClient(choice.Engine, choice.Port, choice.Model)
	if err != nil || choice.Engine != localmodels.HostEngineName {
		return client, err
	}
	// The user may have spent a while choosing the model.
	host, err := currentModelHost(findModelHost, choice.Model)
	if err != nil {
		return nil, err
	}
	client.BaseURL, client.APIKey = host.BaseURL(), host.Key
	client.Prepare = func(ctx context.Context) error {
		shown := false
		host, err := readyModelHost(ctx, findModelHost, choice.Model, func(st localmodels.HostStatus) {
			shown = true
			fmt.Fprintf(os.Stderr, "\r%s", loadingText(st))
		})
		if shown {
			fmt.Fprintln(os.Stderr)
		}
		if err != nil {
			return err
		}
		client.BaseURL, client.APIKey = host.BaseURL(), host.Key
		return nil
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
