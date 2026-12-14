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
	Search  func(context.Context, sessionsearch.Options) (sessionsearch.Report, error)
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
		return &JobResult{Status: JobStatusTerminalFailure, Error: errors.New("SESSION_SEARCH " + code), Output: map[string]any{"code": code}}, nil
	}
	// Only Redis adapters bind SourceQueue to the stream actually read. A
	// caller-supplied websocket label or a shared pool cannot authorize this read.
	if !sessionSearchQueueID.MatchString(h.cfg.OrgID) || !sessionSearchQueueID.MatchString(h.cfg.NodeID) ||
		job == nil || job.Type != JobTypeSessionSearch || (job.Source != "redis" && job.Source != "redis-api") ||
		job.SourceQueue != "jobs:v1:shell:org_"+h.cfg.OrgID+":node:"+h.cfg.NodeID {
		return fail("wrong_source")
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
	return &JobResult{Status: JobStatusSuccess, Output: output}, nil
}

func canonicalSessionSearchUUID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed.String() == value && parsed != uuid.Nil
}
