package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
	"github.com/google/uuid"
)

const JobTypeSessionSearch = "SESSION_SEARCH"

// SessionSearchConfig wires SESSION_SEARCH. The payload identities are not
// trusted on their own: the node must hold a saved owner pin that matches them,
// the live shell permission must be on and the node passcode must be presented,
// and the local remote_search switch must be explicitly on. Any missing piece
// refuses the job.
type SessionSearchConfig struct {
	OrgID, NodeID string
	// PinnedOwnerUserID returns the owner pin saved on this node. It is
	// required: an empty pin refuses every job.
	PinnedOwnerUserID func(context.Context) (string, error)
	// Gate is the live shell permission plus node passcode, the same gate and
	// shared throttle SESSION_TRANSCRIPT_READ uses. Search returns snippets
	// from every session of the worker user, so it is never weaker than that.
	Gate    jobs.ShellGate
	Enabled func() bool
	// Search runs the local search. Returning ErrSessionSearchRootWorker
	// refuses with root_worker instead of search_unavailable.
	Search func(context.Context, sessionsearch.Options) (sessionsearch.Report, error)
	// Audit receives one line per job: job id, result code and hit count.
	// Nothing else may be passed to it. Optional.
	Audit func(format string, args ...any)
}

// ErrSessionSearchRootWorker is what a Search callback returns on a worker
// running as root: native search is scoped to the worker's Unix user, and
// root's home cannot be tied to the account owner.
var ErrSessionSearchRootWorker = errors.New("session search does not run on a root worker")

// sessionSearchWireKeys are the search request keys, the identity and passcode
// keys and the dispatcher's transport metadata. Anything else is refused, as
// for SESSION_TRANSCRIPT_READ.
var sessionSearchWireKeys = map[string]bool{
	"requester_user_id": true, "owner_user_id": true, "query": true, "harness": true, "since": true, "until": true,
	jobs.ShellPasscodePayloadKey: true, "node_id": true, "target_node": true, "timeout_ms": true, "rayId": true,
}

type SessionSearchHandler struct{ cfg SessionSearchConfig }

func NewSessionSearchHandler(cfg SessionSearchConfig) *SessionSearchHandler {
	return &SessionSearchHandler{cfg: cfg}
}

func (h *SessionSearchHandler) wired() bool {
	c := h.cfg
	return c.Enabled != nil && c.Search != nil && c.PinnedOwnerUserID != nil &&
		c.Gate.Enabled != nil && c.Gate.State != nil && c.Gate.Throttle != nil
}

// CanHandle advertises the type only when it is wired and the live shell
// permission is on.
func (h *SessionSearchHandler) CanHandle(kind string) bool {
	return kind == JobTypeSessionSearch && h.wired() && h.cfg.Gate.IsEnabled()
}

var sessionSearchQueueID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (h *SessionSearchHandler) Execute(ctx context.Context, job *Job, _ StreamWriter) (*JobResult, error) {
	// Every refusal is terminal. A retry presents the same payload, so it
	// cannot pass, and a terminal failure acknowledges (and on direct Redis
	// deletes) the request entry holding the query and the passcode instead
	// of leaving it pending for redelivery against the passcode throttle.
	fail := func(code string) (*JobResult, error) {
		h.audit(job, code, 0)
		return &JobResult{Status: JobStatusTerminalFailure, Error: errors.New("SESSION_SEARCH " + code), Output: map[string]any{"code": code}}, nil
	}
	// Only Redis adapters bind SourceQueue to the stream actually read. A
	// caller-supplied websocket label or a shared pool cannot authorize this read.
	if !sessionSearchQueueID.MatchString(h.cfg.OrgID) || !sessionSearchQueueID.MatchString(h.cfg.NodeID) ||
		job == nil || job.Type != JobTypeSessionSearch || (job.Source != "redis" && job.Source != "redis-api") ||
		job.SourceQueue != "jobs:v1:shell:org_"+h.cfg.OrgID+":node:"+h.cfg.NodeID {
		return fail("wrong_source")
	}
	// The stream proves routing; a payload naming another node is still a
	// misrouted job. Both keys are optional, but when present they must name
	// this node. This runs before the passcode gate, so a misrouted job never
	// counts against the throttle.
	for _, key := range []string{"node_id", "target_node"} {
		if value, present := job.Payload[key]; present && value != h.cfg.NodeID {
			return fail("node_mismatch")
		}
	}
	if !h.wired() {
		return fail("unavailable")
	}
	if !h.cfg.Enabled() {
		return fail("disabled")
	}
	passcode, _ := job.Payload[jobs.ShellPasscodePayloadKey].(string)
	if reason := jobs.ShellGateReason(h.cfg.Gate, passcode); reason != "" {
		return fail(reason)
	}
	for key := range job.Payload {
		if !sessionSearchWireKeys[key] {
			return fail("invalid_request")
		}
	}
	requester, requesterOK := job.Payload["requester_user_id"].(string)
	owner, ownerOK := job.Payload["owner_user_id"].(string)
	if !requesterOK || !ownerOK || !canonicalSessionSearchUUID(requester) || !canonicalSessionSearchUUID(owner) {
		return fail("owner_identity_missing")
	}
	if requester != owner {
		return fail("requester_not_owner")
	}
	// The payload is self-asserted, so the saved pin is what binds the job to
	// this node's owner. No pin, an unreadable pin or a malformed pin refuses.
	pinned, err := h.cfg.PinnedOwnerUserID(ctx)
	if err != nil || !canonicalSessionSearchUUID(pinned) {
		return fail("owner_pin_missing")
	}
	if pinned != owner {
		return fail("requester_not_owner")
	}
	query, ok := job.Payload["query"].(string)
	if !ok {
		return fail("invalid_request")
	}
	opts := sessionsearch.Options{Query: query}
	if value, exists := job.Payload["harness"]; exists {
		var valid bool
		opts.Harness, valid = value.(string)
		if !valid {
			return fail("invalid_request")
		}
	}
	// since and until take RFC 3339 (with its offset) or a bare date. A bare
	// date is midnight UTC, not the requester's or the node's local midnight;
	// a caller that means a local day sends RFC 3339 with its offset.
	for key, target := range map[string]*time.Time{"since": &opts.Since, "until": &opts.Until} {
		if value, exists := job.Payload[key]; exists {
			stamp, valid := value.(string)
			if !valid || stamp == "" {
				return fail("invalid_request")
			}
			parsed, parseErr := time.Parse(time.RFC3339, stamp)
			if parseErr != nil {
				parsed, parseErr = time.Parse("2006-01-02", stamp)
			}
			if parseErr != nil {
				return fail("invalid_request")
			}
			*target = parsed
		}
	}
	if strings.TrimSpace(query) == "" || len(query) > 1024 || len(strings.Fields(query)) > 32 ||
		len(opts.Harness) > 0 && opts.Harness != "claude" && opts.Harness != "codex" ||
		!opts.Since.IsZero() && !opts.Until.IsZero() && opts.Until.Before(opts.Since) {
		return fail("invalid_request")
	}
	report, err := h.cfg.Search(ctx, opts)
	if errors.Is(err, ErrSessionSearchRootWorker) {
		return fail("root_worker")
	}
	if err != nil {
		return fail("search_unavailable")
	}
	raw, err := json.Marshal(sessionsearch.ProjectRemote(report))
	if err != nil {
		return fail("search_unavailable")
	}
	var output map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&output) != nil {
		return fail("search_unavailable")
	}
	h.audit(job, "ok", len(report.Hits))
	return &JobResult{Status: JobStatusSuccess, Output: output}, nil
}

// audit writes the one line per job. The job id is passed only when it has the
// queue id shape; the code is a fixed handler code or a shell gate reason,
// never payload text.
func (h *SessionSearchHandler) audit(job *Job, code string, hits int) {
	if h.cfg.Audit == nil {
		return
	}
	id := "-"
	if job != nil && sessionSearchQueueID.MatchString(job.ID) {
		id = job.ID
	}
	h.cfg.Audit("session search job=%s code=%s hits=%d", id, code, hits)
}

func canonicalSessionSearchUUID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed.String() == value && parsed != uuid.Nil
}
