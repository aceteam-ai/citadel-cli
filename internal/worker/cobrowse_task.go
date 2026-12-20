package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsetask"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// CobrowseTaskHandler executes a read-only goal against the node's existing
// browser session manager and a node-local text model.
type CobrowseTaskHandler struct {
	browser cobrowsetask.Browser
	model   cobrowsetask.Model
	orgID   string
	nodeID  string
}

func (h *CobrowseTaskHandler) CanHandle(kind string) bool { return kind == JobTypeCobrowseTask }

func (h *CobrowseTaskHandler) Execute(ctx context.Context, job *Job, _ StreamWriter) (*JobResult, error) {
	if job == nil || job.Payload == nil {
		return nil, errors.New("missing cobrowse task payload")
	}
	if !inventoryQueueID.MatchString(h.orgID) || !inventoryQueueID.MatchString(h.nodeID) ||
		(job.Source != "redis" && job.Source != "redis-api") ||
		job.SourceQueue != "jobs:v1:shell:org_"+h.orgID+":node:"+h.nodeID {
		return nil, errors.New("cobrowse task requires this node's own job stream")
	}
	raw, err := json.Marshal(job.Payload)
	if err != nil || len(raw) > 128<<10 {
		return nil, errors.New("invalid cobrowse task payload")
	}
	var input cobrowsetask.Input
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, errors.New("invalid cobrowse task input")
	}
	endpoint := ""
	if value, found := job.Payload["endpoint"]; found {
		var ok bool
		endpoint, ok = value.(string)
		if !ok {
			return nil, errors.New("invalid local model endpoint")
		}
	}
	if input.Model == "" {
		input.Model = cobrowsetask.DefaultModelName
	}
	model := h.model
	if model == nil {
		model, err = cobrowsetask.NewLocalModel(endpoint, input.Model)
		if err != nil {
			return nil, err
		}
	}
	browser := h.browser
	if browser == nil {
		browser = taskSessionBrowser{manager: platform.GetCobrowseSessionManager()}
	}
	response, err := cobrowsetask.Run(ctx, input, browser, model)
	if err != nil {
		return nil, fmt.Errorf("cobrowse task: %w", err)
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}
	var output map[string]any
	if err := json.Unmarshal(encoded, &output); err != nil {
		return nil, err
	}
	return &JobResult{Status: JobStatusSuccess, Output: output}, nil
}

type taskSessionBrowser struct {
	manager *platform.CobrowseSessionManager
}

func (b taskSessionBrowser) Start(ctx context.Context, url string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	status, err := b.manager.StartSession(url)
	return status.ID, err
}

func (b taskSessionBrowser) Snapshot(ctx context.Context, id string) (cobrowsetask.Snapshot, error) {
	snapshot, err := b.manager.TaskSnapshot(ctx, id)
	if errors.Is(err, platform.ErrHandedOff) {
		return cobrowsetask.Snapshot{}, cobrowsetask.ErrNeedsHuman
	}
	return snapshot, err
}

func (b taskSessionBrowser) Navigate(ctx context.Context, id, url string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := b.manager.Navigate(id, url)
	if errors.Is(err, platform.ErrHandedOff) {
		return cobrowsetask.ErrNeedsHuman
	}
	return err
}

func (b taskSessionBrowser) Extract(ctx context.Context, id, selector string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if selector == "" {
		selector = "body"
	}
	result, err := b.manager.ExtractBounded(id, selector, nil, 2048)
	if errors.Is(err, platform.ErrHandedOff) || errors.Is(err, platform.ErrPasswordValue) {
		return "", cobrowsetask.ErrNeedsHuman
	}
	return result.Text, err
}
