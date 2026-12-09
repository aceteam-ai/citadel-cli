package worker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

type cobrowsePrivacyHandler struct{ err error }

func (h cobrowsePrivacyHandler) CanHandle(kind string) bool { return kind == JobTypeCobrowseSession }
func (h cobrowsePrivacyHandler) Execute(context.Context, *Job, StreamWriter) (*JobResult, error) {
	return &JobResult{Status: JobStatusTerminalFailure, Error: h.err}, nil
}

type cobrowsePrivacySource struct {
	*MockJobSource
	status    map[string]any
	failedErr error
}

func (s *cobrowsePrivacySource) Fail(ctx context.Context, job *Job, err error, data map[string]any) error {
	s.failedErr = err
	s.status = jobprivacy.FailureData(job.Type, job.Payload, err, data)
	return s.MockJobSource.Fail(ctx, job, err, s.status)
}

func TestRunnerCobrowseInputPrivacyAcrossTerminalSinks(t *testing.T) {
	const sentinel = "SYNTHETIC-TYPED-SECRET-2053"
	job := &Job{ID: "synthetic-job", Type: JobTypeCobrowseSession,
		Payload: map[string]any{"action": "type", "text": sentinel, "session_id": "synthetic-session"}}
	partial := &platform.ActionIncompleteError{
		Action: "type", Cause: errors.New("remote rejected " + sentinel),
		Effects: platform.ActionEffects{Dispatched: true, TypedLength: len(sentinel), TypedUnconfirmed: true},
	}
	source := &cobrowsePrivacySource{MockJobSource: NewMockJobSource("fixture", nil)}
	var logs []string
	runner := NewRunner(source, []JobHandler{cobrowsePrivacyHandler{err: partial}}, RunnerConfig{
		ActivityFn: func(_ string, message string) { logs = append(logs, message) },
	})
	writer := &MockStreamWriter{}
	runner.WithStreamWriterFactory(func(*Job) StreamWriter { return writer })
	ctx := context.Background()
	proceed, stream, started := runner.claimJob(ctx, job)
	if !proceed {
		t.Fatal("fixture claim refused")
	}
	if runner.executeJob(ctx, job, stream, started, false, 0) {
		t.Fatal("terminal fixture succeeded")
	}
	if len(source.FailedJobs()) != 1 || source.status["terminal_failure"] != true || !writer.errored {
		t.Fatalf("terminal sinks missing: failed=%d status=%v event=%t", len(source.FailedJobs()), source.status, writer.errored)
	}
	for _, retained := range []string{
		strings.Join(logs, "\n"), writer.erroredErr.Error(), source.failedErr.Error(), source.status["error"].(string),
	} {
		if strings.Contains(retained, sentinel) || !strings.Contains(retained, "input may have been sent") {
			t.Fatalf("terminal sink lost privacy or partial-effect guidance: %q", retained)
		}
	}
}
