package worker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
)

func sessionSearchAuditedHandler(lines *[]string, search func(context.Context, sessionsearch.Options) (sessionsearch.Report, error)) *SessionSearchHandler {
	return NewSessionSearchHandler(SessionSearchConfig{
		OrgID: "org", NodeID: "node",
		PinnedOwnerUserID: func(context.Context) (string, error) { return sessionSearchOwner, nil },
		Gate:              sessionSearchGate(true, true),
		Enabled:           func() bool { return true },
		Search:            search,
		Audit: func(format string, args ...any) {
			*lines = append(*lines, fmt.Sprintf(format, args...))
		},
	})
}

func sessionSearchJob(extra map[string]any) *Job {
	payload := map[string]any{"requester_user_id": sessionSearchOwner, "owner_user_id": sessionSearchOwner, "query": "private phrase", "passcode": sessionSearchPIN}
	for key, value := range extra {
		payload[key] = value
	}
	return &Job{ID: "job-1", Type: JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: payload}
}

// Like SESSION_TRANSCRIPT_READ, the payload is a strict allowlist and any
// node_id or target_node must name this node.
func TestSessionSearchStrictPayloadAndNodeID(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra map[string]any
		want  string
	}{
		{"own node and transport metadata", map[string]any{"node_id": "node", "target_node": "node", "timeout_ms": 5000.0, "rayId": "r", "harness": "codex", "until": "2026-12-01T00:00:00+02:00"}, "success"},
		{"other node id", map[string]any{"node_id": "other"}, "node_mismatch"},
		{"other target node", map[string]any{"target_node": "other"}, "node_mismatch"},
		{"non-string node id", map[string]any{"node_id": 7.0}, "node_mismatch"},
		{"unknown key", map[string]any{"path": "/etc"}, "invalid_request"},
		{"file selector", map[string]any{"session_path": "x"}, "invalid_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := 0
			var lines []string
			h := sessionSearchAuditedHandler(&lines, func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
				called++
				return sessionsearch.Report{}, nil
			})
			result, err := h.Execute(context.Background(), sessionSearchJob(tc.extra), nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "success" {
				if result.Status != JobStatusSuccess || called != 1 {
					t.Fatalf("result = %+v, calls = %d", result, called)
				}
				return
			}
			if result.Status != JobStatusTerminalFailure || result.Output["code"] != tc.want || called != 0 {
				t.Fatalf("result = %+v, calls = %d", result, called)
			}
		})
	}
}

// A node mismatch is refused before the passcode gate, so a misrouted job
// never counts against the shared throttle.
func TestSessionSearchNodeMismatchDoesNotSpendThrottle(t *testing.T) {
	gate := sessionSearchGate(true, true)
	h := NewSessionSearchHandler(SessionSearchConfig{
		OrgID: "org", NodeID: "node",
		PinnedOwnerUserID: func(context.Context) (string, error) { return sessionSearchOwner, nil },
		Gate:              gate,
		Enabled:           func() bool { return true },
		Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
			return sessionsearch.Report{}, nil
		},
	})
	for i := 0; i < 64; i++ {
		result, _ := h.Execute(context.Background(), sessionSearchJob(map[string]any{"node_id": "other", "passcode": "0000-0000"}), nil)
		if result.Output["code"] != "node_mismatch" {
			t.Fatalf("result = %+v", result)
		}
	}
	if reason := jobs.ShellGateReason(gate, sessionSearchPIN); reason != "" {
		t.Fatalf("misrouted jobs spent the shared throttle: %q", reason)
	}
}

// A root worker gets its own refusal code rather than the generic
// search_unavailable.
func TestSessionSearchRootWorkerRefusal(t *testing.T) {
	var lines []string
	h := sessionSearchAuditedHandler(&lines, func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
		return sessionsearch.Report{}, ErrSessionSearchRootWorker
	})
	result, err := h.Execute(context.Background(), sessionSearchJob(nil), nil)
	if err != nil || result.Status != JobStatusTerminalFailure || result.Output["code"] != "root_worker" {
		t.Fatalf("root result = %+v, %v", result, err)
	}
	h = sessionSearchAuditedHandler(&lines, func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
		return sessionsearch.Report{}, sessionsearch.ErrUnavailable
	})
	result, _ = h.Execute(context.Background(), sessionSearchJob(nil), nil)
	if result.Output["code"] != "search_unavailable" {
		t.Fatalf("unavailable result = %+v", result)
	}
}

// One audit line per job, carrying only the job id, the code and the hit
// count: never the query, the passcode, an identity or a hit's text.
func TestSessionSearchAuditLine(t *testing.T) {
	var lines []string
	h := sessionSearchAuditedHandler(&lines, func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
		return sessionsearch.Report{Hits: []sessionsearch.Hit{
			{ID: "00000000-0000-0000-0000-000000000001", Harness: "claude", Title: "private title", Snippets: []sessionsearch.Snippet{{Kind: "reply", Text: "private phrase", Time: time.Now()}}},
			{ID: "00000000-0000-0000-0000-000000000002", Harness: "codex", Title: "other"},
		}}, nil
	})
	if result, _ := h.Execute(context.Background(), sessionSearchJob(nil), nil); result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v", result)
	}
	refused := sessionSearchJob(map[string]any{"passcode": "0000-0000"})
	refused.ID = "bad id with spaces"
	if _, err := h.Execute(context.Background(), refused, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"session search job=job-1 code=ok hits=2",
		"session search job=- code=" + jobs.ReasonPasscodeInvalid + " hits=0",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("audit lines = %q, want %q", lines, want)
	}
	for _, line := range lines {
		for _, secret := range []string{"private", sessionSearchPIN, "0000-0000", sessionSearchOwner} {
			if strings.Contains(line, secret) {
				t.Fatalf("audit line leaked %q: %s", secret, line)
			}
		}
	}
}
