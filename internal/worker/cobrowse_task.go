package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowsetask"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

// CobrowseTaskHandler executes a read-only goal against the node's existing
// browser session manager and a node-local text model.
type CobrowseTaskHandler struct {
	browser        cobrowsetask.Browser
	model          cobrowsetask.Model
	orgID          string
	nodeID         string
	engines        func(context.Context) []status.LocalEngine
	desktopEnabled func() bool
	passcode       jobs.ShellGate
}

func (h *CobrowseTaskHandler) CanHandle(kind string) bool {
	return kind == JobTypeCobrowseTask && h.desktopEnabled != nil && h.desktopEnabled()
}

func (h *CobrowseTaskHandler) Execute(ctx context.Context, job *Job, _ StreamWriter) (*JobResult, error) {
	refuse := func(err error) (*JobResult, error) {
		return &JobResult{Status: JobStatusFailure, Error: err}, err
	}
	if h.desktopEnabled == nil || !h.desktopEnabled() {
		return refuse(legacyPermissionRefusal(JobTypeCobrowseTask))
	}
	if job == nil {
		return nil, errors.New("missing cobrowse task payload")
	}
	if !inventoryQueueID.MatchString(h.orgID) || !inventoryQueueID.MatchString(h.nodeID) ||
		(job.Source != "redis" && job.Source != "redis-api") ||
		job.SourceQueue != "jobs:v1:shell:org_"+h.orgID+":node:"+h.nodeID {
		return nil, errors.New("cobrowse task requires this node's own job stream")
	}
	if job.Payload == nil {
		return nil, errors.New("missing cobrowse task payload")
	}
	if h.passcode.State == nil {
		return refuse(jobs.DesktopRefusal(jobs.ReasonPasscodeUnavailable))
	}
	presented, _ := job.Payload[jobs.ShellPasscodePayloadKey].(string)
	if reason := jobs.ShellGateReason(h.passcode, presented); reason != "" {
		return refuse(jobs.DesktopRefusal(reason))
	}
	payload := make(map[string]any, len(job.Payload))
	for key, value := range job.Payload {
		if key != jobs.ShellPasscodePayloadKey {
			payload[key] = value
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil || len(raw) > 128<<10 {
		return nil, errors.New("invalid cobrowse task payload")
	}
	var input cobrowsetask.Input
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, errors.New("invalid cobrowse task input")
	}
	if _, found := job.Payload["endpoint"]; found {
		return nil, errors.New("task endpoint is controlled by this node")
	}
	if input.Model == "" {
		input.Model = cobrowsetask.DefaultModelName
	}
	model := h.model
	if model == nil {
		list := h.engines
		if list == nil {
			list = status.DiscoverLocalEngines
		}
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		available := list(probeCtx)
		cancel()
		port := 0
		for _, engine := range available {
			for _, name := range engine.Models {
				if name == input.Model && engine.Port > 0 && engine.Port <= 65535 {
					port = engine.Port
					break
				}
			}
			if port != 0 {
				break
			}
		}
		if port == 0 {
			return nil, errors.New("requested node-local model is unavailable")
		}
		model, err = cobrowsetask.NewLocalModel(fmt.Sprintf("http://127.0.0.1:%d", port), input.Model)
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
		if input.StartURL != "" && response.SessionID != "" {
			if stopper, ok := browser.(interface {
				Stop(context.Context, string) error
			}); ok {
				_ = stopper.Stop(context.Background(), response.SessionID)
			}
		}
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
	status, err := b.manager.StartSessionWithDownloadDeny(url, nil, nil, 0, 0)
	return status.ID, err
}

func (b taskSessionBrowser) Stop(_ context.Context, id string) error {
	return b.manager.Stop(id)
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
	result, err := b.manager.TaskExtract(ctx, id, selector)
	if errors.Is(err, platform.ErrHandedOff) || errors.Is(err, platform.ErrPasswordValue) {
		return "", cobrowsetask.ErrNeedsHuman
	}
	return result, err
}

// taskScrollPoint is where the wheel event lands. The session manager scrolls
// the nearest scrollable container under that point, else the page itself.
const taskScrollPoint = 1.0

func (b taskSessionBrowser) Scroll(ctx context.Context, id string, dy float64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	x, y := taskScrollPoint, taskScrollPoint
	_, err := b.manager.Scroll(id, "", &x, &y, 0, dy)
	if errors.Is(err, platform.ErrHandedOff) {
		return cobrowsetask.ErrNeedsHuman
	}
	return err
}
