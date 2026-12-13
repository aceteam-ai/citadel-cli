package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
)

const (
	sessionSearchOwner = "123e4567-e89b-42d3-a456-426614174000"
	sessionSearchOther = "123e4567-e89b-42d3-a456-426614174001"
	sessionSearchPIN   = "2468-1357"
)

// sessionSearchGate is a live shell gate whose passcode is sessionSearchPIN.
func sessionSearchGate(shell, set bool) jobs.ShellGate {
	return jobs.ShellGate{
		Enabled: func() bool { return shell },
		State: func() (jobs.PasscodeState, error) {
			return jobs.PasscodeState{Set: set, Check: jobs.BoolCheck(func(pin string) bool { return pin == sessionSearchPIN })}, nil
		},
		Throttle: jobs.NewPasscodeThrottle(),
	}
}

func TestSessionSearchOwnerAndSourceGate(t *testing.T) {
	called := 0
	h := NewSessionSearchHandler(SessionSearchConfig{
		OrgID: "org", NodeID: "node",
		PinnedOwnerUserID: func(context.Context) (string, error) { return sessionSearchOwner, nil },
		Gate:              sessionSearchGate(true, true),
		Enabled:           func() bool { return true },
		Search: func(_ context.Context, opts sessionsearch.Options) (sessionsearch.Report, error) {
			called++
			if opts.Query != "private phrase" || opts.Since.Format("2006-01-02") != "2026-11-23" {
				t.Fatalf("options = %+v", opts)
			}
			return sessionsearch.Report{Hits: []sessionsearch.Hit{{ID: "00000000-0000-0000-0000-000000000001", Harness: "claude", Title: "found", Snippets: []sessionsearch.Snippet{{Kind: "reply", Text: "private phrase", Time: time.Now()}}}}}, nil
		},
	})
	job := &Job{Type: JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": sessionSearchOwner, "owner_user_id": sessionSearchOwner, "query": "private phrase", "since": "2026-11-23", "passcode": sessionSearchPIN}}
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
			copy.Payload = map[string]any{"requester_user_id": sessionSearchOwner, "owner_user_id": sessionSearchOwner, "query": "private phrase", "since": "2026-11-23", "passcode": sessionSearchPIN}
			change(&copy)
			result, err := h.Execute(context.Background(), &copy, nil)
			if err != nil || result.Status != JobStatusTerminalFailure || called != 0 || strings.Contains(result.Error.Error(), "private phrase") {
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
		Gate:              sessionSearchGate(true, true),
		Enabled:           func() bool { return false },
		Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
			called = true
			return sessionsearch.Report{}, nil
		},
	}
	job := &Job{Type: JobTypeSessionSearch, Source: "redis-api", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": sessionSearchOwner, "owner_user_id": sessionSearchOwner, "query": "private phrase", "passcode": sessionSearchPIN}}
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

func TestSessionSearchAdvertisedAndClassifiedAsKnown(t *testing.T) {
	known := false
	for _, jt := range allKnownJobTypes {
		if jt == JobTypeSessionSearch {
			known = true
		}
	}
	if !known {
		t.Fatalf("%s is missing from allKnownJobTypes", JobTypeSessionSearch)
	}
	h := NewSessionSearchHandler(SessionSearchConfig{
		OrgID: "org", NodeID: "node",
		PinnedOwnerUserID: func(context.Context) (string, error) { return sessionSearchOwner, nil },
		Gate:              sessionSearchGate(true, true),
		Enabled:           func() bool { return true },
		Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
			return sessionsearch.Report{}, nil
		},
	})
	runner := NewRunner(NewMockJobSource("test", nil), []JobHandler{h}, RunnerConfig{})
	advertised := false
	for _, jt := range runner.SupportedJobTypes() {
		advertised = advertised || jt == JobTypeSessionSearch
	}
	if !advertised {
		t.Fatal("wired handler is not advertised in the supported job types")
	}
	refusal := runner.unavailableJobRefusal(JobTypeSessionSearch)
	if refusal == nil || refusal.Reason != "handler_unavailable" || strings.Contains(refusal.Message, "update the node") {
		t.Fatalf("known type classified as unknown: %+v", refusal)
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
		{"malformed pin", sessionSearchOwner, sessionSearchOwner, "owner", nil, "owner_pin_missing"},
		{"pin read failure", sessionSearchOwner, sessionSearchOwner, sessionSearchOwner, errors.New("read failed"), "owner_pin_missing"},
		{"no pin", sessionSearchOwner, sessionSearchOwner, "", nil, "owner_pin_missing"},
		{"matching pin", sessionSearchOwner, sessionSearchOwner, sessionSearchOwner, nil, "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := 0
			h := NewSessionSearchHandler(SessionSearchConfig{
				OrgID: "org", NodeID: "node",
				PinnedOwnerUserID: func(context.Context) (string, error) { return tc.pin, tc.pinErr },
				Gate:              sessionSearchGate(true, true),
				Enabled:           func() bool { return true },
				Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
					called++
					return sessionsearch.Report{}, nil
				},
			})
			job := &Job{Type: JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": tc.requester, "owner_user_id": tc.owner, "query": "private phrase", "passcode": sessionSearchPIN}}
			result, err := h.Execute(context.Background(), job, nil)
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if tc.want == "success" {
				if result.Status != JobStatusSuccess || called != 1 {
					t.Fatalf("result = %+v, calls = %d", result, called)
				}
			} else if result.Status != JobStatusTerminalFailure || result.Output["code"] != tc.want || called != 0 || strings.Contains(result.Error.Error(), "private phrase") {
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

// Matching payload identities are self-asserted, so they never authorize a
// search on their own: the saved pin, the live shell permission and the node
// passcode are each required, and a wrong passcode counts against the shared
// throttle.
func TestSessionSearchRequiresPinShellAndPasscode(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pin        string
		shell, set bool
		passcode   any
		want       string
	}{
		{"self-asserted identities without a pin", "", true, true, sessionSearchPIN, "owner_pin_missing"},
		{"shell permission off", sessionSearchOwner, false, true, sessionSearchPIN, jobs.ReasonShellDisabled},
		{"no node passcode configured", sessionSearchOwner, true, false, sessionSearchPIN, jobs.ReasonPasscodeNotSet},
		{"missing passcode", sessionSearchOwner, true, true, nil, jobs.ReasonPasscodeInvalid},
		{"wrong passcode", sessionSearchOwner, true, true, "0000-0000", jobs.ReasonPasscodeInvalid},
		{"all gates pass", sessionSearchOwner, true, true, sessionSearchPIN, "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := 0
			h := NewSessionSearchHandler(SessionSearchConfig{
				OrgID: "org", NodeID: "node",
				PinnedOwnerUserID: func(context.Context) (string, error) { return tc.pin, nil },
				Gate:              sessionSearchGate(tc.shell, tc.set),
				Enabled:           func() bool { return true },
				Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
					called++
					return sessionsearch.Report{}, nil
				},
			})
			if got := h.CanHandle(JobTypeSessionSearch); got != tc.shell {
				t.Fatalf("CanHandle = %v with shell permission %v", got, tc.shell)
			}
			payload := map[string]any{"requester_user_id": sessionSearchOther, "owner_user_id": sessionSearchOther, "query": "private phrase"}
			if tc.pin != "" {
				payload["requester_user_id"], payload["owner_user_id"] = tc.pin, tc.pin
			}
			if tc.passcode != nil {
				payload["passcode"] = tc.passcode
			}
			job := &Job{Type: JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: payload}
			result, err := h.Execute(context.Background(), job, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "success" {
				if result.Status != JobStatusSuccess || called != 1 {
					t.Fatalf("result = %+v, calls = %d", result, called)
				}
				return
			}
			if result.Status != JobStatusTerminalFailure || result.Output["code"] != tc.want || called != 0 ||
				strings.Contains(result.Error.Error(), "private phrase") || strings.Contains(result.Error.Error(), sessionSearchPIN) {
				t.Fatalf("result = %+v, calls = %d", result, called)
			}
		})
	}
}

// A wrong passcode on SESSION_SEARCH spends the same throttle the other
// passcode-gated jobs use, so it cannot be used to guess the passcode freely.
func TestSessionSearchWrongPasscodeUsesSharedThrottle(t *testing.T) {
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
	throttled := false
	for i := 0; i < 64 && !throttled; i++ {
		job := &Job{Type: JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": sessionSearchOwner, "owner_user_id": sessionSearchOwner, "query": "q", "passcode": "0000-0000"}}
		result, _ := h.Execute(context.Background(), job, nil)
		throttled = result.Output["code"] == jobs.ReasonPasscodeThrottled
	}
	if !throttled {
		t.Fatal("repeated wrong passcodes were never throttled")
	}
	if reason := jobs.ShellGateReason(gate, sessionSearchPIN); reason != jobs.ReasonPasscodeThrottled {
		t.Fatalf("shared throttle not engaged for other gated jobs: %q", reason)
	}
}

// The direct-Redis request entry holds the query and the passcode, so the
// terminal acknowledgment deletes it, as for SESSION_TRANSCRIPT_READ.
func TestSessionSearchDirectRedisAckDeletesRequestEntry(t *testing.T) {
	queue := "jobs:v1:shell:org_org:node:node"
	_, source, raw := setupWorkerIntegration(t, queue, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "search-1", "type": JobTypeSessionSearch,
		"payload": `{"query":"private phrase","passcode":"` + sessionSearchPIN + `"}`})
	job, err := source.Next(ctx)
	if err != nil || job == nil || job.Type != JobTypeSessionSearch {
		t.Fatalf("delivery = %+v, %v", job, err)
	}
	if err := source.Ack(ctx, job); err != nil {
		t.Fatal(err)
	}
	if rows, err := raw.XRange(ctx, queue, id, id).Result(); err != nil || len(rows) != 0 {
		t.Fatalf("request entry with the query survived the acknowledgment: %v %v", rows, err)
	}
}

// Every job is refused until the node has an owner pin, so the refusal path is
// the common one. It must be terminal through the real runner: the request
// entry with the query and passcode is deleted and nothing stays pending for
// redelivery against the passcode throttle.
func TestSessionSearchRefusalThroughRunnerDeletesRequestEntry(t *testing.T) {
	queue := "jobs:v1:shell:org_org:node:node"
	_, source, raw := setupWorkerIntegration(t, queue, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h := NewSessionSearchHandler(SessionSearchConfig{
		OrgID: "org", NodeID: "node",
		PinnedOwnerUserID: func(context.Context) (string, error) { return "", nil },
		Gate:              sessionSearchGate(true, true),
		Enabled:           func() bool { return true },
		Search: func(context.Context, sessionsearch.Options) (sessionsearch.Report, error) {
			t.Fatal("searched without a pin")
			return sessionsearch.Report{}, nil
		},
	})
	id := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "search-2", "type": JobTypeSessionSearch,
		"payload": `{"requester_user_id":"` + sessionSearchOwner + `","owner_user_id":"` + sessionSearchOwner + `","query":"private phrase","passcode":"` + sessionSearchPIN + `"}`})
	job, err := source.Next(ctx)
	if err != nil || job == nil || job.Type != JobTypeSessionSearch {
		t.Fatalf("delivery = %+v, %v", job, err)
	}
	runner := NewRunner(source, []JobHandler{h}, RunnerConfig{NodeID: "node", ActivityFn: func(string, string) {}})
	runner.WithStreamWriterFactory(CreateRedisStreamWriterFactory(ctx, source))
	proceed, stream, start := runner.claimJob(ctx, job)
	if !proceed {
		t.Fatal("claim refused")
	}
	runner.executeJob(ctx, job, stream, start, false, 0)
	if rows, err := raw.XRange(ctx, queue, id, id).Result(); err != nil || len(rows) != 0 {
		t.Fatalf("refused request entry survived: %v %v", rows, err)
	}
	if pending, err := raw.XPending(ctx, queue, "test-workers").Result(); err != nil || pending.Count != 0 {
		t.Fatal("refused job remained pending for redelivery")
	}
}
