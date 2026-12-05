package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
)

const (
	sessionSearchOwner = "123e4567-e89b-42d3-a456-426614174000"
	sessionSearchOther = "123e4567-e89b-42d3-a456-426614174001"
)

func TestSessionSearchOwnerAndSourceGate(t *testing.T) {
	called := 0
	h := NewSessionSearchHandler(SessionSearchConfig{
		OrgID: "org", NodeID: "node",
		PinnedOwnerUserID: func(context.Context) (string, error) { return sessionSearchOwner, nil },
		Enabled:           func() bool { return true },
		Search: func(_ context.Context, opts sessionsearch.Options) (sessionsearch.Report, error) {
			called++
			if opts.Query != "private phrase" || opts.Since.Format("2006-01-02") != "2026-11-23" {
				t.Fatalf("options = %+v", opts)
			}
			return sessionsearch.Report{Hits: []sessionsearch.Hit{{ID: "00000000-0000-0000-0000-000000000001", Harness: "claude", Title: "found", Snippets: []sessionsearch.Snippet{{Kind: "reply", Text: "private phrase", Time: time.Now()}}}}}, nil
		},
	})
	job := &Job{Type: JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": sessionSearchOwner, "owner_user_id": sessionSearchOwner, "query": "private phrase", "since": "2026-11-23"}}
	for name, change := range map[string]func(*Job){
		"shared pool":     func(j *Job) { j.SourceQueue = "jobs:v1:shell:org_org" },
		"other node":      func(j *Job) { j.SourceQueue = "jobs:v1:shell:org_org:node:other" },
		"websocket label": func(j *Job) { j.Source = "websocket" },
		"other user":      func(j *Job) { j.Payload["requester_user_id"] = sessionSearchOther },
		"missing user":    func(j *Job) { delete(j.Payload, "requester_user_id") },
		"missing owner":   func(j *Job) { delete(j.Payload, "owner_user_id") },
		"malformed owner": func(j *Job) { j.Payload["owner_user_id"] = "owner" },
	} {
		t.Run(name, func(t *testing.T) {
			copy := *job
			copy.Payload = map[string]any{"requester_user_id": sessionSearchOwner, "owner_user_id": sessionSearchOwner, "query": "private phrase", "since": "2026-11-23"}
			change(&copy)
			result, err := h.Execute(context.Background(), &copy, nil)
			if err != nil || result.Status != JobStatusFailure || called != 0 || strings.Contains(result.Error.Error(), "private phrase") {
				t.Fatalf("gate result = %+v, err = %v, search calls = %d", result, err, called)
			}
		})
	}
	result, err := h.Execute(context.Background(), job, nil)
	if err != nil || result.Status != JobStatusSuccess || called != 1 {
		t.Fatalf("owner result = %+v, err = %v, search calls = %d", result, err, called)
	}
	hits, ok := result.Output["hits"].([]any)
	if !ok || len(hits) != 1 {
		t.Fatalf("bounded output missing hit: %+v", result.Output)
	}
}

func TestSessionSearchDisabledAndMissingOwnerFailClosed(t *testing.T) {
	called := false
	config := SessionSearchConfig{OrgID: "org", NodeID: "node",
		PinnedOwnerUserID: func(context.Context) (string, error) { return sessionSearchOwner, nil },
		Enabled:           func() bool { return false },
		Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
			called = true
			return sessionsearch.Report{}, nil
		},
	}
	job := &Job{Type: JobTypeSessionSearch, Source: "redis-api", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": sessionSearchOwner, "owner_user_id": sessionSearchOwner, "query": "private phrase"}}
	h := NewSessionSearchHandler(config)
	result, err := h.Execute(context.Background(), job, nil)
	if err != nil || result.Output["code"] != "disabled" || called {
		t.Fatalf("disabled result = %+v, err = %v, search called = %v", result, err, called)
	}
	config.Search = nil
	h = NewSessionSearchHandler(config)
	if h.CanHandle(JobTypeSessionSearch) {
		t.Fatal("unwired search advertised the job")
	}
	result, err = h.Execute(context.Background(), job, nil)
	if err != nil || result.Output["code"] != "unavailable" || called {
		t.Fatalf("unwired result = %+v, err = %v, search called = %v", result, err, called)
	}
}

func TestSessionSearchIdentityRefusals(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		requester, owner, pin string
		pinErr                error
		want                  string
	}{
		{"missing requester", "", sessionSearchOwner, "", nil, "owner_identity_missing"},
		{"missing owner", sessionSearchOwner, "", "", nil, "owner_identity_missing"},
		{"malformed requester", "owner", sessionSearchOwner, "", nil, "owner_identity_missing"},
		{"malformed owner", sessionSearchOwner, strings.ToUpper(sessionSearchOwner), "", nil, "owner_identity_missing"},
		{"nil UUID", sessionSearchOwner, "00000000-0000-0000-0000-000000000000", "", nil, "owner_identity_missing"},
		{"requester mismatch", sessionSearchOther, sessionSearchOwner, "", nil, "requester_not_owner"},
		{"pin mismatch", sessionSearchOwner, sessionSearchOwner, sessionSearchOther, nil, "requester_not_owner"},
		{"malformed pin", sessionSearchOwner, sessionSearchOwner, "owner", nil, "owner_identity_missing"},
		{"pin read failure", sessionSearchOwner, sessionSearchOwner, "", errors.New("read failed"), "owner_identity_missing"},
		{"no pin", sessionSearchOwner, sessionSearchOwner, "", nil, "success"},
		{"matching pin", sessionSearchOwner, sessionSearchOwner, sessionSearchOwner, nil, "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := 0
			h := NewSessionSearchHandler(SessionSearchConfig{
				OrgID: "org", NodeID: "node",
				PinnedOwnerUserID: func(context.Context) (string, error) { return tc.pin, tc.pinErr },
				Enabled:           func() bool { return true },
				Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
					called++
					return sessionsearch.Report{}, nil
				},
			})
			job := &Job{Type: JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": tc.requester, "owner_user_id": tc.owner, "query": "private phrase"}}
			result, err := h.Execute(context.Background(), job, nil)
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if tc.want == "success" {
				if result.Status != JobStatusSuccess || called != 1 {
					t.Fatalf("result = %+v, calls = %d", result, called)
				}
			} else if result.Status != JobStatusFailure || result.Output["code"] != tc.want || called != 0 || strings.Contains(result.Error.Error(), "private phrase") {
				t.Fatalf("result = %+v, calls = %d", result, called)
			}
		})
	}
}

func TestSessionSearchSourcePrecedesIdentity(t *testing.T) {
	h := NewSessionSearchHandler(SessionSearchConfig{
		OrgID: "org", NodeID: "node",
		Enabled: func() bool { t.Fatal("read switch before source gate"); return false },
		Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
			t.Fatal("searched before source gate")
			return sessionsearch.Report{}, nil
		},
	})
	result, err := h.Execute(context.Background(), &Job{Type: JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org", Payload: nil}, nil)
	if err != nil || result.Output["code"] != "wrong_source" {
		t.Fatalf("source result = %+v, err = %v", result, err)
	}
}
