package worker

import (
	"context"
	"strconv"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
)

// LaneOperationConfig wires LANE_OPERATION (#1659). Every field is required;
// a missing one leaves the type unadvertised and every job refused.
type LaneOperationConfig struct {
	OrgID, NodeID string
	// Tickets are issued over the node-local socket after process proof.
	Tickets *laneop.BindTickets
	// Gate is the live shell permission plus node passcode, the same gate
	// SHELL_COMMAND uses. Enabled, State and Throttle must all be set.
	Gate    jobs.ShellGate
	Service *laneop.Service
	// Available reports whether tmux can serve lane operations here. It is
	// consulted on every advertisement, so production caches it.
	Available func() bool
}

// LaneOperationHandler serves the aceteam lane_capture and lane_send wire
// contract. Order is load-bearing: exact own-node stream and node id first (so
// a misrouted job never touches the passcode throttle), then the shell gate,
// then the strict payload, then tmux.
type LaneOperationHandler struct{ cfg LaneOperationConfig }

func NewLaneOperationHandler(cfg LaneOperationConfig) *LaneOperationHandler {
	return &LaneOperationHandler{cfg: cfg}
}

func (h *LaneOperationHandler) wired() bool {
	c := h.cfg
	return inventoryQueueID.MatchString(c.OrgID) && inventoryQueueID.MatchString(c.NodeID) &&
		c.Gate.Enabled != nil && c.Gate.State != nil && c.Gate.Throttle != nil &&
		c.Service != nil && c.Service.Exec != nil && c.Service.Ledger != nil &&
		c.Available != nil && c.Available()
}

// CanHandle advertises LANE_OPERATION only when tmux is usable, the gates are
// wired and the live shell permission is on.
func (h *LaneOperationHandler) CanHandle(kind string) bool {
	return kind == JobTypeLaneOperation && h.wired() && h.cfg.Gate.IsEnabled()
}

// RefusalFor explains an unadvertised LANE_OPERATION without executing it.
func (h *LaneOperationHandler) RefusalFor(jobType string) *jobs.ShellRefusal {
	if jobType != JobTypeLaneOperation {
		return nil
	}
	if !h.wired() {
		return &jobs.ShellRefusal{Reason: "capability_unavailable", Message: "LANE_OPERATION needs a Linux node with tmux 3.2 or newer, run as the lane's own user"}
	}
	if !h.cfg.Gate.IsEnabled() {
		return jobs.WorkflowShellRefusal(jobs.ReasonShellDisabled)
	}
	return nil
}

func laneRefusal(reason string) *jobs.ShellRefusal {
	return &jobs.ShellRefusal{Reason: reason, Message: "LANE_OPERATION refused: " + reason}
}

// laneWireKeys are the payload keys aceteam's LaneJobEnvelope sends, plus the
// dispatcher's transport metadata. Anything else is refused.
var laneWireKeys = map[string]bool{
	"operation": true, "lane": true, "lease_id": true, "node_id": true, "pane": true,
	"pane_pid": true, "session_id": true,
	"harness":   true,
	"max_bytes": true, "message": true, "offer_id": true, jobs.ShellPasscodePayloadKey: true,
	"target_node": true, "timeout_ms": true, "rayId": true,
	"tmux_server_pid": true, "harness_pid": true, "harness_start": true,
}

var laneVerifyKeys = map[string]bool{
	"operation": true, "ticket": true, "expected_label": true, "node_id": true,
	"target_node": true, "timeout_ms": true, "rayId": true,
	"incumbent_pane": true, "incumbent_pane_pid": true, "incumbent_session_id": true,
	"incumbent_tmux_server_pid": true, "incumbent_harness_pid": true,
	"incumbent_harness_start": true,
}

func (h *LaneOperationHandler) Execute(ctx context.Context, job *Job, _ StreamWriter) (*JobResult, error) {
	if job == nil || job.Type != JobTypeLaneOperation || !h.wired() {
		return nil, laneRefusal("capability_unavailable")
	}
	// Only the Redis adapters bind SourceQueue to the stream actually read,
	// the same proof LANE_INVENTORY requires.
	if (job.Source != "redis" && job.Source != "redis-api") || job.SourceQueue != "jobs:v1:shell:org_"+h.cfg.OrgID+":node:"+h.cfg.NodeID {
		return nil, laneRefusal("stream_mismatch")
	}
	str := func(key string) (string, bool) {
		v, ok := job.Payload[key]
		if !ok {
			return "", false
		}
		s, ok := v.(string)
		return s, ok
	}
	if node, ok := str("node_id"); !ok || node != h.cfg.NodeID {
		return nil, laneRefusal("node_mismatch")
	}
	if target, present := job.Payload["target_node"]; present && target != h.cfg.NodeID {
		return nil, laneRefusal("node_mismatch")
	}
	operation, _ := str("operation")
	if operation == "verify" {
		if h.cfg.Tickets == nil {
			return nil, laneRefusal("capability_unavailable")
		}
		// Verification discloses process facts, so it follows the live shell
		// permission even though a local proof ticket needs no passcode. The
		// permission is read again after the ticket is consumed.
		if !h.cfg.Gate.IsEnabled() {
			return nil, jobs.WorkflowShellRefusal(jobs.ReasonShellDisabled)
		}
		for key := range job.Payload {
			if !laneVerifyKeys[key] {
				return nil, laneRefusal("invalid_request")
			}
		}
		ticket, okTicket := str("ticket")
		label, okLabel := str("expected_label")
		if !okTicket || !okLabel || !laneop.LanePattern.MatchString(label) {
			return nil, laneRefusal("invalid_request")
		}
		facts, err := h.cfg.Tickets.Consume(ctx, ticket, label)
		if err != nil {
			return nil, laneRefusal("binding_ticket_invalid")
		}
		output := map[string]any{"status": "verified", "facts": facts}
		if _, present := job.Payload["incumbent_pane"]; present {
			fields := []string{"incumbent_pane", "incumbent_pane_pid", "incumbent_session_id", "incumbent_tmux_server_pid", "incumbent_harness_pid", "incumbent_harness_start"}
			values := make([]string, len(fields))
			for i, field := range fields {
				value, valid := str(field)
				if !valid || value == "" {
					return nil, laneRefusal("invalid_request")
				}
				values[i] = value
			}
			if values[0] == facts.Pane && values[1] == facts.PanePID && values[2] == facts.SessionID &&
				values[3] == facts.TmuxServerPID && values[4] == facts.HarnessPID && values[5] == facts.HarnessStart {
				output["incumbent_alive"] = true
			} else {
				old := laneop.BoundIdentity{TmuxServerPID: values[3], HarnessPID: values[4], HarnessStart: values[5]}
				if h.cfg.Service.IncumbentDead == nil || !h.cfg.Service.IncumbentDead(old) {
					return nil, laneRefusal("lane_live_elsewhere")
				}
				output["incumbent_alive"] = false
			}
		} else {
			for key := range job.Payload {
				if len(key) >= len("incumbent_") && key[:len("incumbent_")] == "incumbent_" {
					return nil, laneRefusal("invalid_request")
				}
			}
		}
		if !h.cfg.Gate.IsEnabled() {
			return nil, jobs.WorkflowShellRefusal(jobs.ReasonShellDisabled)
		}
		return &JobResult{Status: JobStatusSuccess, Output: output}, nil
	}
	passcode, _ := str(jobs.ShellPasscodePayloadKey)
	rejectSend := func(reason string) (*JobResult, error) {
		offer, _ := str("offer_id")
		if !laneop.OfferPattern.MatchString(offer) {
			offer = ""
		}
		return &JobResult{Status: JobStatusSuccess, Output: laneop.SendResult{Status: laneop.StatusRejected, Reason: reason}.Map(offer)}, nil
	}
	if reason := jobs.ShellGateReason(h.cfg.Gate, passcode); reason != "" {
		if operation == "send" {
			// A send result is read only from a successful end event; an
			// error would leave the offer submission_unknown forever.
			return rejectSend(reason)
		}
		return nil, &jobs.ShellRefusal{Reason: reason, Message: "LANE_OPERATION refused by the node shell gate: " + reason}
	}
	for key := range job.Payload {
		if !laneWireKeys[key] {
			if operation == "send" {
				return rejectSend("invalid_request")
			}
			return nil, laneRefusal("invalid_request")
		}
	}
	lane, _ := str("lane")
	lease, _ := str("lease_id")
	pane, _ := str("pane")
	panePID, _ := str("pane_pid")
	sessionID, _ := str("session_id")
	serverPID, serverOK := str("tmux_server_pid")
	harnessPID, harnessOK := str("harness_pid")
	harnessStart, startOK := str("harness_start")
	if !laneop.LanePattern.MatchString(lane) || !laneop.PanePattern.MatchString(pane) || !validLease(lease) ||
		!laneop.ValidPaneBinding(panePID, sessionID) || !serverOK || !harnessOK || !startOK {
		if operation == "send" {
			return rejectSend("invalid_request")
		}
		return nil, laneRefusal("invalid_request")
	}
	identity := laneop.BoundIdentity{TmuxServerPID: serverPID, HarnessPID: harnessPID, HarnessStart: harnessStart}
	switch operation {
	case "capture":
		if _, present := job.Payload["harness"]; present {
			return nil, laneRefusal("invalid_request")
		}
		raw, _ := str("max_bytes")
		limit, err := strconv.Atoi(raw)
		if err != nil || strconv.Itoa(limit) != raw || limit <= 0 || limit > laneop.MaxCaptureBytes {
			return nil, laneRefusal("invalid_bound")
		}
		if _, present := job.Payload["message"]; present {
			return nil, laneRefusal("invalid_request")
		}
		result, err := h.cfg.Service.CaptureAttested(ctx, pane, limit, panePID, sessionID, identity, passcode)
		if err != nil {
			reason := "tmux_unavailable"
			if refusal, ok := err.(*laneop.Refusal); ok {
				reason = refusal.Reason
			}
			return nil, laneRefusal(reason)
		}
		return &JobResult{Status: JobStatusSuccess, Output: result.Map()}, nil
	case "send":
		if _, present := job.Payload["harness"]; present {
			return rejectSend("invalid_request")
		}
		message, okMessage := str("message")
		offer, _ := str("offer_id")
		if _, present := job.Payload["max_bytes"]; present || !okMessage || !laneop.ValidMessage(message) || !laneop.OfferPattern.MatchString(offer) {
			return rejectSend("invalid_request")
		}
		result := h.cfg.Service.Send(ctx, laneop.SendRequest{Lane: lane, LeaseID: lease, NodeID: h.cfg.NodeID, Pane: pane, PanePID: panePID, SessionID: sessionID,
			Identity: &identity, OfferID: offer, Message: message})
		return &JobResult{Status: JobStatusSuccess, Output: result.Map(offer)}, nil
	default:
		return nil, laneRefusal("invalid_request")
	}
}

func validLease(lease string) bool {
	if lease == "" || len(lease) > 128 {
		return false
	}
	for _, r := range lease {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	return true
}
