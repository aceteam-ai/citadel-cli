package redis

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	goredis "github.com/redis/go-redis/v9"
)

// Classify from the original stream entry, not a caller-supplied type. Fetch
// capabilities, lane send literals, transcript cursors, session search
// queries, document pages, browser tasks and desktop input must disappear after ACK.
var acknowledgeFileFetch = goredis.NewScript(`
local entries = redis.call('XRANGE', KEYS[1], ARGV[2], ARGV[2])
local kind = ''
if #entries > 0 then
  local fields = entries[1][2]
  local payload = ''
  for i = 1, #fields, 2 do
    if fields[i] == 'type' then kind = fields[i + 1] end
    if fields[i] == 'payload' then payload = fields[i + 1] end
  end
  if kind == '' and payload ~= '' then
    local ok, decoded = pcall(cjson.decode, payload)
    if ok and type(decoded) == 'table' then kind = decoded['type'] end
  end
end
local acknowledged = redis.call('XACK', KEYS[1], ARGV[1], ARGV[2])
if acknowledged == 1 and (kind == 'FILE_FETCH' or kind == 'OBJECT_PULL' or kind == 'FILE_WRITE_CHUNK' or (type(kind) == 'string' and string.sub(kind, 1, 10) == 'CONTAINER_') or kind == 'LANE_OPERATION' or kind == 'SESSION_TRANSCRIPT_READ' or kind == 'SESSION_SEARCH' or kind == 'DOCUMENT_PARSE' or kind == 'COBROWSE_TASK' or kind == 'VNC_TYPE' or kind == 'VNC_ACTIONS' or kind == 'llm_inference') then redis.call('XDEL', KEYS[1], ARGV[2]) end
return acknowledged
`)

// AckFileFetchJob atomically acknowledges and removes a FILE_FETCH delivery.
// The same removal applies to every other kind in the script above, including
// DOCUMENT_PARSE (citadel-cli#2298), whose entry carries the page bytes, and
// FILE_WRITE_CHUNK, whose entry carries file bytes, and
// VNC_TYPE / VNC_ACTIONS, whose entries carry typed desktop input, and
// llm_inference, whose entries carry the caller's conversation.
func (c *Client) AckFileFetchJob(ctx context.Context, queue, messageID string) error {
	if queue == "" {
		queue = c.queueName
	}
	return acknowledgeFileFetch.Run(ctx, c.client, []string{queue}, c.consumerGroup, messageID).Err()
}

// AckLaneOperationJob removes the original message literal after terminal ACK.
func (c *Client) AckLaneOperationJob(ctx context.Context, queue, messageID string) error {
	return c.AckFileFetchJob(ctx, queue, messageID)
}

// AckSessionTranscriptReadJob removes the original request entry, which holds
// the page cursor and the node passcode, after terminal ACK.
func (c *Client) AckSessionTranscriptReadJob(ctx context.Context, queue, messageID string) error {
	return c.AckFileFetchJob(ctx, queue, messageID)
}

// AckSessionSearchJob removes the original request entry, which holds the
// search query and the node passcode, after terminal ACK.
func (c *Client) AckSessionSearchJob(ctx context.Context, queue, messageID string) error {
	return c.AckFileFetchJob(ctx, queue, messageID)
}

// MarshalJSON omits credential-bearing fields from retained job envelopes.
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
