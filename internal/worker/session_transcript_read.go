package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
)

// JobTypeSessionTranscriptRead returns one bounded page of a bound lane's
// harness conversation, read on this node and never retained by it.
const JobTypeSessionTranscriptRead = "SESSION_TRANSCRIPT_READ"

// ErrSessionUnbound is what a SessionTranscriptConfig.Resolve returns when the
// node observes no Claude Code, Codex, Qwen Code, opencode or pi session for the bound pane.
var ErrSessionUnbound = errors.New("no harness session is observed for the bound pane")

// LaneBinding rechecks a lane job's binding against the live node. The
// production implementation is laneop.Service.
type LaneBinding interface {
	VerifyBound(ctx context.Context, paneID, panePID, sessionID string, identity laneop.BoundIdentity) error
}

// SessionTranscriptConfig wires SESSION_TRANSCRIPT_READ. Every field except
// Audit is required; a missing one leaves the type unadvertised and every job
// refused.
type SessionTranscriptConfig struct {
	OrgID, NodeID string
	// Gate is the live shell permission plus node passcode, the same gate
	// LANE_OPERATION capture uses. The job returns conversation content from
	// the lane, which is more than a screen capture shows, so it is never
	// available when capture is not.
	Gate    jobs.ShellGate
	Binding LaneBinding
	// Resolve maps the observed pane (tmux pane process and server) and the
	// bound harness process to the harness and session id the node itself
	// sees for it. The session must belong to that harness process. The
	// caller never supplies either.
	Resolve func(ctx context.Context, panePID, serverPID, harnessPID string) (harness, sessionID string, err error)
	// Open opens the transcript for that session on this node's own account.
	Open func(harness, id string) (*sessiontranscript.Reader, func() error, error)
	// Available reports whether lane bindings can be verified here.
	Available func() bool
	// Audit receives one line per job: job id, lane, byte count and status.
	// Nothing else may be passed to it.
	Audit func(format string, args ...any)
}

// SessionTranscriptReadHandler serves SESSION_TRANSCRIPT_READ. Order is
// load-bearing, as for LANE_OPERATION: exact own-node stream and node id first
// (so a misrouted job never touches the passcode throttle), then the shell
// gate, then the strict payload, then the live binding, then the file.
type SessionTranscriptReadHandler struct{ cfg SessionTranscriptConfig }

func NewSessionTranscriptReadHandler(cfg SessionTranscriptConfig) *SessionTranscriptReadHandler {
	return &SessionTranscriptReadHandler{cfg: cfg}
}

func (h *SessionTranscriptReadHandler) wired() bool {
	c := h.cfg
	return inventoryQueueID.MatchString(c.OrgID) && inventoryQueueID.MatchString(c.NodeID) &&
		c.Gate.Enabled != nil && c.Gate.State != nil && c.Gate.Throttle != nil &&
		c.Binding != nil && c.Resolve != nil && c.Open != nil && c.Available != nil && c.Available()
}

// CanHandle advertises the type only when it is wired and the live shell
// permission is on.
func (h *SessionTranscriptReadHandler) CanHandle(kind string) bool {
	return kind == JobTypeSessionTranscriptRead && h.wired() && h.cfg.Gate.IsEnabled()
}

// RefusalFor explains an unadvertised SESSION_TRANSCRIPT_READ without
// executing it.
func (h *SessionTranscriptReadHandler) RefusalFor(jobType string) *jobs.ShellRefusal {
	if jobType != JobTypeSessionTranscriptRead {
		return nil
	}
	if !h.wired() {
		return &jobs.ShellRefusal{Reason: "capability_unavailable", Message: "SESSION_TRANSCRIPT_READ needs a Linux node with tmux 3.2 or newer, run as the lane's own user"}
	}
	if !h.cfg.Gate.IsEnabled() {
		return jobs.WorkflowShellRefusal(jobs.ReasonShellDisabled)
	}
	return nil
}

func transcriptRefusal(reason string) *jobs.ShellRefusal {
	return &jobs.ShellRefusal{Reason: reason, Message: "SESSION_TRANSCRIPT_READ refused: " + reason}
}

// transcriptWireKeys are the lane envelope keys, the page request keys and the
// dispatcher's transport metadata. Anything else is refused.
var transcriptWireKeys = map[string]bool{
	"lane": true, "lease_id": true, "node_id": true, "pane": true, "pane_pid": true, "session_id": true,
	"tmux_server_pid": true, "harness_pid": true, "harness_start": true,
	"cursor": true, "direction": true, "max_bytes": true, "max_turns": true,
	jobs.ShellPasscodePayloadKey: true, "target_node": true, "timeout_ms": true, "rayId": true,
}

// transcriptSelectorKeys name a file or a harness session. A caller may never
// choose either, so they get a distinct reason rather than a generic refusal.
var transcriptSelectorKeys = map[string]bool{
	"path": true, "file": true, "file_path": true, "filename": true, "transcript": true, "transcript_path": true,
	"session_path": true, "harness": true, "harness_session_id": true, "thread_id": true, "transcript_id": true,
	"id": true, "dir": true, "root": true,
}

// A cursor is a file offset (t1) or, for a conversation database, a row
// position: creation time and row id (o1 for opencode, a1 for Antigravity).
// Each ends in a checksum the reader verifies.
var transcriptCursorPattern = regexp.MustCompile(`^(t1\.[0-9]{1,19}\.[ls]|o1\.[0-9]{1,19}\.[A-Za-z0-9_~-]{1,128}|a1\.[0-9]{1,19}\.[A-Za-z0-9_~-]{1,128})\.[0-9a-f]{8}$`)

// JobReadBudget is the file bytes one remote read may touch, a quarter of the
// local command's. A first page also reads at most the reader's 4 MiB summary
// window.
const JobReadBudget = 8 << 20

// transcriptResultCap is the largest marshaled result the handler returns. A
// variable only so a test can lower it to exercise the refusal.
var transcriptResultCap = sessiontranscript.MaxPageBytes

// indexReserve is the page budget given up so a first page can carry its
// index entry inside the same 64 KiB result.
const indexReserve = 2 << 10

func parseTranscriptBound(raw any, present bool, def, max int) (int, bool) {
	if !present {
		return def, true
	}
	var n int
	switch v := raw.(type) {
	case string:
		parsed, err := strconv.Atoi(v)
		if err != nil || strconv.Itoa(parsed) != v {
			return 0, false
		}
		n = parsed
	case float64:
		if v != float64(int(v)) {
			return 0, false
		}
		n = int(v)
	case int:
		n = v
	default:
		return 0, false
	}
	if n <= 0 || n > max {
		return 0, false
	}
	return n, true
}

func (h *SessionTranscriptReadHandler) audit(job *Job, lane string, bytes int, status string) {
	if h.cfg.Audit == nil {
		return
	}
	id := "-"
	if job != nil && inventoryQueueID.MatchString(job.ID) {
		id = job.ID
	}
	if !laneop.LanePattern.MatchString(lane) {
		lane = "-"
	}
	h.cfg.Audit("session transcript read job=%s lane=%s bytes=%d status=%s", id, lane, bytes, status)
}

func (h *SessionTranscriptReadHandler) Execute(ctx context.Context, job *Job, _ StreamWriter) (*JobResult, error) {
	lane := ""
	refuse := func(reason string) (*JobResult, error) {
		h.audit(job, lane, 0, "refused:"+reason)
		return nil, transcriptRefusal(reason)
	}
	if job == nil || job.Type != JobTypeSessionTranscriptRead || !h.wired() {
		return refuse("capability_unavailable")
	}
	// Only the Redis adapters bind SourceQueue to the stream actually read,
	// the same proof LANE_INVENTORY and LANE_OPERATION require.
	if (job.Source != "redis" && job.Source != "redis-api") || job.SourceQueue != "jobs:v1:shell:org_"+h.cfg.OrgID+":node:"+h.cfg.NodeID {
		return refuse("stream_mismatch")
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
		return refuse("node_mismatch")
	}
	if target, present := job.Payload["target_node"]; present && target != h.cfg.NodeID {
		return refuse("node_mismatch")
	}
	passcode, _ := str(jobs.ShellPasscodePayloadKey)
	if reason := jobs.ShellGateReason(h.cfg.Gate, passcode); reason != "" {
		h.audit(job, lane, 0, "refused:"+reason)
		return nil, &jobs.ShellRefusal{Reason: reason, Message: "SESSION_TRANSCRIPT_READ refused by the node shell gate: " + reason}
	}
	for key := range job.Payload {
		if transcriptSelectorKeys[key] {
			return refuse("caller_selector_refused")
		}
		if !transcriptWireKeys[key] {
			return refuse("invalid_request")
		}
	}
	lane, _ = str("lane")
	lease, _ := str("lease_id")
	pane, _ := str("pane")
	panePID, _ := str("pane_pid")
	sessionID, _ := str("session_id")
	serverPID, serverOK := str("tmux_server_pid")
	harnessPID, harnessOK := str("harness_pid")
	harnessStart, startOK := str("harness_start")
	if !laneop.LanePattern.MatchString(lane) || !laneop.PanePattern.MatchString(pane) || !validLease(lease) ||
		!laneop.ValidPaneBinding(panePID, sessionID) || !serverOK || !harnessOK || !startOK {
		return refuse("invalid_request")
	}
	identity := laneop.BoundIdentity{TmuxServerPID: serverPID, HarnessPID: harnessPID, HarnessStart: harnessStart}

	direction := "older"
	if raw, present := job.Payload["direction"]; present {
		d, ok := raw.(string)
		if !ok || (d != "older" && d != "newer") {
			return refuse("invalid_request")
		}
		direction = d
	}
	cursor := ""
	if raw, present := job.Payload["cursor"]; present {
		c, ok := raw.(string)
		if !ok || !transcriptCursorPattern.MatchString(c) {
			return refuse("cursor_invalid")
		}
		cursor = c
	}
	if direction == "newer" && cursor == "" {
		return refuse("cursor_invalid")
	}
	maxBytesRaw, hasBytes := job.Payload["max_bytes"]
	maxBytes, ok := parseTranscriptBound(maxBytesRaw, hasBytes, sessiontranscript.MaxPageBytes, sessiontranscript.MaxPageBytes)
	if !ok || maxBytes < sessiontranscript.MinPageBytes {
		return refuse("invalid_bound")
	}
	maxTurnsRaw, hasTurns := job.Payload["max_turns"]
	maxTurns, ok := parseTranscriptBound(maxTurnsRaw, hasTurns, sessiontranscript.MaxPageTurns, sessiontranscript.MaxPageTurns)
	if !ok {
		return refuse("invalid_bound")
	}

	verify := func() string {
		if err := h.cfg.Binding.VerifyBound(ctx, pane, panePID, sessionID, identity); err != nil {
			var refusal *laneop.Refusal
			if errors.As(err, &refusal) {
				return refusal.Reason
			}
			return "tmux_unavailable"
		}
		return ""
	}
	// The lane's binding as the job recorded it must still describe the live
	// pane before anything is opened.
	if reason := verify(); reason != "" {
		return refuse(reason)
	}
	harness, id, err := h.cfg.Resolve(ctx, panePID, serverPID, harnessPID)
	if err != nil {
		if errors.Is(err, ErrSessionUnbound) {
			return refuse("session_not_bound")
		}
		return refuse("transcript_unavailable")
	}
	reader, closeFile, err := h.cfg.Open(harness, id)
	if err != nil {
		return refuse("transcript_unavailable")
	}
	defer closeFile()

	first := direction == "older" && cursor == ""
	pageBytes := maxBytes
	if first && pageBytes-indexReserve >= sessiontranscript.MinPageBytes {
		pageBytes -= indexReserve
	} else {
		first = false
	}
	if reader.SetLimits(maxTurns, pageBytes) != nil || reader.SetReadBudget(JobReadBudget) != nil {
		return refuse("invalid_bound")
	}
	var page sessiontranscript.Page
	if direction == "newer" {
		page, err = reader.After(ctx, cursor)
	} else {
		page, err = reader.Before(ctx, cursor)
	}
	if err != nil {
		if errors.Is(err, sessiontranscript.ErrCursor) {
			return refuse("cursor_invalid")
		}
		return refuse("transcript_unavailable")
	}
	var index *sessiontranscript.Index
	if first {
		if idx, err := reader.Summary(ctx); err == nil {
			index = &idx
		}
	}
	// A binding that changed while the file was read discards the page.
	if reason := verify(); reason != "" {
		return refuse(reason)
	}

	turns := page.Turns
	if turns == nil {
		turns = []sessiontranscript.Turn{}
	}
	next := page.Older
	if direction == "newer" {
		next = page.Newer
	}
	out := map[string]any{
		"lane":            lane,
		"harness":         page.Harness,
		"turns":           turns,
		"next_cursor":     next,
		"newer_cursor":    page.Newer,
		"start_reached":   page.StartReached,
		"more":            page.More,
		"bounded":         page.Bounded,
		"truncated":       page.Truncated,
		"adapter_version": page.AdapterVersion,
		"degraded":        page.Degraded,
		"skipped":         page.Skipped,
	}
	if page.DegradedReason != "" {
		out["degraded_reason"] = page.DegradedReason
	}
	if index != nil {
		out["index"] = index
	}
	raw, err := json.Marshal(out)
	if err != nil || len(raw) > transcriptResultCap {
		return refuse("result_too_large")
	}
	// Output crosses the wire through several writers, so hand them plain
	// JSON values, as LANE_INVENTORY does, not typed pointers.
	var plain map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&plain) != nil {
		return refuse("result_too_large")
	}
	h.audit(job, lane, len(raw), "ok")
	return &JobResult{Status: JobStatusSuccess, Output: plain}, nil
}
