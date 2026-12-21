package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
)

func (s *RedisSource) ackDelivery(ctx context.Context, kind string, payload map[string]any, queue, messageID string) error {
	if kind == JobTypeCobrowseTask {
		return s.client.AckFileFetchJob(ctx, queue, messageID)
	}
	if kind == JobTypeFileFetch || kind == JobTypeObjectPull || jobprivacy.VNCInputField(kind) != "" {
		return s.client.AckFileFetchJob(ctx, queue, messageID)
	}
	if kind == JobTypeLaneOperation {
		return s.client.AckLaneOperationJob(ctx, queue, messageID)
	}
	// A document page rides the entry as base64; remove it once terminal.
	if kind == JobTypeDocumentParse {
		return s.client.AckFileFetchJob(ctx, queue, messageID)
	}
	if kind == JobTypeSessionTranscriptRead {
		return s.client.AckSessionTranscriptReadJob(ctx, queue, messageID)
	}
	// An inference entry carries the caller's conversation. Delete it at its
	// terminal ACK, including a copy an unserved requeue added under a new id
	// (aceteam-ai/aceteam#16052).
	if kind == JobTypeLLMInference {
		return s.client.AckFileFetchJob(ctx, queue, messageID)
	}
	// The request entry holds the search query and the node passcode.
	if kind == JobTypeSessionSearch {
		return s.client.AckSessionSearchJob(ctx, queue, messageID)
	}
	// File content and typed text are disposable after terminal ack. Retries
	// remain pending in the stream until the job reaches a terminal outcome.
	if kind == JobTypeCobrowseSession {
		if action, _ := payload["action"].(string); action == "stage_file" || jobprivacy.CobrowseInputField(kind, payload) != "" {
			return s.client.AckStagedFileJob(ctx, queue, messageID)
		}
	}
	if queue != "" {
		return s.client.AckJobOnQueue(ctx, queue, messageID)
	}
	return s.client.AckJob(ctx, messageID)
}

func (job Job) MarshalJSON() ([]byte, error) {
	type plain Job
	safe := plain(job)
	if job.media != nil || jobprivacy.IsPrivatePayload(job.Type) || jobprivacy.IsPrivateMedia(job.Type, job.Payload) {
		safe.Payload, safe.RawPayload = nil, nil
	} else if retained, changed := jobprivacy.Retained(job.Type, job.Payload); changed {
		// The raw stream bytes carry the same fields, so drop them.
		safe.Payload = retained
		safe.RawPayload = nil
	}
	return json.Marshal(safe)
}

func (job Job) Format(state fmt.State, verb rune) {
	if job.media != nil || jobprivacy.IsPrivateMedia(job.Type, job.Payload) {
		_, _ = io.WriteString(state, "<MEDIA_GENERATE job; payload omitted>")
		return
	}
	if jobprivacy.IsPrivatePayload(job.Type) {
		_, _ = io.WriteString(state, "<credential-bearing job; payload omitted>")
		return
	}
	type plain Job
	safe := plain(job)
	if retained, changed := jobprivacy.Retained(job.Type, job.Payload); changed {
		safe.Payload = retained
		safe.RawPayload = nil
	}
	_, _ = fmt.Fprintf(state, fmt.FormatString(state, verb), safe)
}
