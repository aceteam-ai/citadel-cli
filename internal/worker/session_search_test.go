package worker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
)

func TestSessionSearchOwnerAndSourceGate(t *testing.T) {
	called := 0
	h := NewSessionSearchHandler(SessionSearchConfig{
		OrgID: "org", NodeID: "node",
		OwnerUserID: func(context.Context) (string, error) { return "owner", nil },
		Enabled:     func() bool { return true },
		Search: func(_ context.Context, opts sessionsearch.Options) (sessionsearch.Report, error) {
			called++
			if opts.Query != "private phrase" || opts.Since.Format("2006-01-02") != "2026-11-23" {
				t.Fatalf("options = %+v", opts)
			}
			return sessionsearch.Report{Hits: []sessionsearch.Hit{{ID: "00000000-0000-0000-0000-000000000001", Harness: "claude", Title: "found", Snippets: []sessionsearch.Snippet{{Kind: "reply", Text: "private phrase", Time: time.Now()}}}}}, nil
		},
	})
	job := &Job{Type: JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": "owner", "query": "private phrase", "since": "2026-11-23"}}
	for name, change := range map[string]func(*Job){
		"shared pool":     func(j *Job) { j.SourceQueue = "jobs:v1:shell:org_org" },
		"other node":      func(j *Job) { j.SourceQueue = "jobs:v1:shell:org_org:node:other" },
		"websocket label": func(j *Job) { j.Source = "websocket" },
		"other user":      func(j *Job) { j.Payload["requester_user_id"] = "other" },
		"missing user":    func(j *Job) { delete(j.Payload, "requester_user_id") },
	} {
		t.Run(name, func(t *testing.T) {
			copy := *job
			copy.Payload = map[string]any{"requester_user_id": "owner", "query": "private phrase", "since": "2026-11-23"}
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
		OwnerUserID: func(context.Context) (string, error) { return "owner", nil },
		Enabled:     func() bool { return false },
		Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
			called = true
			return sessionsearch.Report{}, nil
		},
	}
	job := &Job{Type: JobTypeSessionSearch, Source: "redis-api", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": "owner", "query": "private phrase"}}
	h := NewSessionSearchHandler(config)
	result, err := h.Execute(context.Background(), job, nil)
	if err != nil || result.Output["code"] != "disabled" || called {
		t.Fatalf("disabled result = %+v, err = %v, search called = %v", result, err, called)
	}
	config.OwnerUserID = nil
	h = NewSessionSearchHandler(config)
	if h.CanHandle(JobTypeSessionSearch) {
		t.Fatal("missing trusted owner identity advertised the job")
	}
	result, err = h.Execute(context.Background(), job, nil)
	if err != nil || result.Output["code"] != "unavailable" || called {
		t.Fatalf("unwired result = %+v, err = %v, search called = %v", result, err, called)
	}
}
