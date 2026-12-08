package worker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/status"
)

func TestLLMUnservedJobsRetryUnlessPinned(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pinned  bool
		engines []status.LocalEngine
		want    JobStatus
	}{
		{name: "no engine", want: JobStatusRetry},
		{name: "different model", engines: []status.LocalEngine{{Name: "bonsai", Models: []string{"other"}}}, want: JobStatusRetry},
		{name: "pinned no engine", pinned: true, want: JobStatusFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := hotswapJob()
			if tc.pinned {
				job.Payload["target_node"] = "synthetic-node"
			}
			h := NewLLMInferenceHandler().WithLocalEngines(func(context.Context) []status.LocalEngine { return tc.engines })
			result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != tc.want {
				t.Fatalf("status = %s, want %s", result.Status, tc.want)
			}
			if tc.pinned {
				if !strings.Contains(result.Error.Error(), "engine not serving") {
					t.Fatalf("pinned error = %v", result.Error)
				}
			} else {
				var unserved *InferenceUnservedError
				if !errors.As(result.Error, &unserved) {
					t.Fatalf("retry missing unserved marker: %v", result.Error)
				}
			}
		})
	}
}

func TestLLMSwapRefusalRetriesUnpinned(t *testing.T) {
	h := NewLLMInferenceHandler().WithSwapper(&fakeSwapper{err: &SwapPreflightBlockedError{Backend: "bonsai", Reason: "image_missing"}})
	result, err := h.Execute(context.Background(), hotswapJob(), &MockStreamWriter{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != JobStatusRetry {
		t.Fatalf("status = %s, want retry", result.Status)
	}
	if got := result.Output["reason"]; got != "image_missing" {
		t.Fatalf("reason = %v", got)
	}
}
