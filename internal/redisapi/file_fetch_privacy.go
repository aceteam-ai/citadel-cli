package redisapi

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
)

func (job Job) MarshalJSON() ([]byte, error) {
	type plain Job
	safe := plain(job)
	if job.media != nil || jobprivacy.IsPrivatePayload(job.Type) || jobprivacy.IsPrivateMedia(job.Type, job.Payload) {
		safe.Payload, safe.RawPayload, safe.RawData = nil, nil, nil
	} else if retained, changed := jobprivacy.Retained(job.Type, job.Payload); changed {
		// The raw stream bytes carry the same fields, so drop them.
		safe.Payload = retained
		safe.RawPayload, safe.RawData = nil, nil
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
		safe.RawPayload, safe.RawData = nil, nil
	}
	_, _ = fmt.Fprintf(state, fmt.FormatString(state, verb), safe)
}
