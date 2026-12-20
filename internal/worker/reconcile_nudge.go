package worker

import (
	"context"
	"errors"
	"regexp"
)

// ReconcileNudgeConfig binds a reconcile request to this worker's own stream.
// Nudge returns false when the pull loop is not available yet.
type ReconcileNudgeConfig struct {
	OrgID, NodeID string
	Disabled      func() bool
	Nudge         func() bool
}

type ReconcileNudgeHandler struct{ cfg ReconcileNudgeConfig }

func NewReconcileNudgeHandler(cfg ReconcileNudgeConfig) *ReconcileNudgeHandler {
	return &ReconcileNudgeHandler{cfg: cfg}
}

func (*ReconcileNudgeHandler) CanHandle(kind string) bool { return kind == JobTypeReconcile }

var reconcileQueueID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (h *ReconcileNudgeHandler) Execute(_ context.Context, job *Job, _ StreamWriter) (*JobResult, error) {
	fail := func(reason string) (*JobResult, error) {
		return &JobResult{Status: JobStatusFailure, Error: errors.New(reason)}, nil
	}
	if !reconcileQueueID.MatchString(h.cfg.OrgID) || !reconcileQueueID.MatchString(h.cfg.NodeID) ||
		job == nil || job.Type != JobTypeReconcile || (job.Source != "redis" && job.Source != "redis-api") ||
		job.SourceQueue != "jobs:v1:shell:org_"+h.cfg.OrgID+":node:"+h.cfg.NodeID {
		return fail("RECONCILE requires this node's per-node stream")
	}
	if h.cfg.Disabled != nil && h.cfg.Disabled() {
		return &JobResult{Status: JobStatusSuccess, Output: map[string]any{"nudged": false, "reason": "reconcile_disabled"}}, nil
	}
	if h.cfg.Nudge == nil || !h.cfg.Nudge() {
		return fail("reconcile loop unavailable")
	}
	return &JobResult{Status: JobStatusSuccess, Output: map[string]any{"nudged": true}}, nil
}
