package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
	"github.com/google/uuid"
)

const JobTypeSessionSearch = "SESSION_SEARCH"

// SessionSearchConfig accepts server-attested identities only from the
// authenticated, per-node job stream. PinnedOwnerUserID is an optional local
// enrollment pin; an empty value means that no pin has been saved yet.
type SessionSearchConfig struct {
	OrgID, NodeID     string
	PinnedOwnerUserID func(context.Context) (string, error)
	Enabled           func() bool
	Search            func(context.Context, sessionsearch.Options) (sessionsearch.Report, error)
}

type SessionSearchHandler struct{ cfg SessionSearchConfig }

func NewSessionSearchHandler(cfg SessionSearchConfig) *SessionSearchHandler {
	return &SessionSearchHandler{cfg: cfg}
}

func (h *SessionSearchHandler) CanHandle(kind string) bool {
	return kind == JobTypeSessionSearch && h.cfg.Enabled != nil && h.cfg.Search != nil
}

var sessionSearchQueueID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (h *SessionSearchHandler) Execute(ctx context.Context, job *Job, _ StreamWriter) (*JobResult, error) {
	fail := func(code string) (*JobResult, error) {
		return &JobResult{Status: JobStatusFailure, Error: errors.New("SESSION_SEARCH " + code), Output: map[string]any{"code": code}}, nil
	}
	// Only Redis adapters bind SourceQueue to the stream actually read. A
	// caller-supplied websocket label or a shared pool cannot authorize this read.
	if !sessionSearchQueueID.MatchString(h.cfg.OrgID) || !sessionSearchQueueID.MatchString(h.cfg.NodeID) ||
		job == nil || job.Type != JobTypeSessionSearch || (job.Source != "redis" && job.Source != "redis-api") ||
		job.SourceQueue != "jobs:v1:shell:org_"+h.cfg.OrgID+":node:"+h.cfg.NodeID {
		return fail("wrong_source")
	}
	if !h.CanHandle(JobTypeSessionSearch) {
		return fail("unavailable")
	}
	requester, requesterOK := job.Payload["requester_user_id"].(string)
	owner, ownerOK := job.Payload["owner_user_id"].(string)
	if !requesterOK || !ownerOK || !canonicalSessionSearchUUID(requester) || !canonicalSessionSearchUUID(owner) {
		return fail("owner_identity_missing")
	}
	if requester != owner {
		return fail("requester_not_owner")
	}
	if h.cfg.PinnedOwnerUserID != nil {
		pinned, err := h.cfg.PinnedOwnerUserID(ctx)
		if err != nil || pinned != "" && !canonicalSessionSearchUUID(pinned) {
			return fail("owner_identity_missing")
		}
		if pinned != "" && pinned != owner {
			return fail("requester_not_owner")
		}
	}
	if !h.cfg.Enabled() {
		return fail("disabled")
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
