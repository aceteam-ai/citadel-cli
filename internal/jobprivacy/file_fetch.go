// Package jobprivacy keeps delivery credentials out of retained job diagnostics.
package jobprivacy

import (
	"errors"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

const FileFetch = "FILE_FETCH"
const ObjectPull = "OBJECT_PULL"

// FileWriteChunk carries raw file bytes in its content field.
const FileWriteChunk = "FILE_WRITE_CHUNK"

func IsPrivatePayload(kind string) bool {
	return kind == FileFetch || kind == ObjectPull || kind == FileWriteChunk || strings.HasPrefix(kind, "CONTAINER_")
}

// LaneOperation's send payload carries literal text for an agent pane
// (citadel-cli#1659). It is user content, so it is dropped from every retained
// copy of that job type, like a credential.
const LaneOperation = "LANE_OPERATION"
const SessionSearch = "SESSION_SEARCH"

// LaneMessageKey is the LANE_OPERATION field holding that text.
const LaneMessageKey = "message"
const SessionQueryKey = "query"

// LaneTicketKey is the LANE_OPERATION verify field holding a local bind
// ticket. It is a live bearer value for up to a minute, so it is dropped from
// every retained copy, including a verify that was refused before consumption.
const LaneTicketKey = "ticket"

// SessionTranscriptRead reads a bound lane's harness conversation. Its payload
// carries a page cursor, which names a position in that conversation, so it is
// dropped from every retained copy. The answer itself never enters a retained
// copy: handlers return it only as the job's terminal event.
const SessionTranscriptRead = "SESSION_TRANSCRIPT_READ"

// TranscriptCursorKey is the SESSION_TRANSCRIPT_READ field holding that cursor.
const TranscriptCursorKey = "cursor"

// LLMInference payloads carry the user's conversation: chat messages or a
// prompt, plus tool and response schemas. They are needed for execution only
// and are dropped from every retained copy (dead-letter entries, logs, Job JSON
// and fmt output), so a job that dead-letters after its caller is gone leaves
// no copy of the conversation behind (aceteam-ai/aceteam#16052).
const LLMInference = "llm_inference"

// llmInferenceContentKeys are the LLMInference fields holding user content.
var llmInferenceContentKeys = [...]string{"messages", "prompt", "tools", "tool_choice", "response_format"}

func withoutLLMInferenceContent(kind string, payload map[string]any) (map[string]any, bool) {
	if kind != LLMInference {
		return payload, false
	}
	found := false
	for _, k := range llmInferenceContentKeys {
		if _, ok := payload[k]; ok {
			found = true
			break
		}
	}
	if !found {
		return payload, false
	}
	out := make(map[string]any, len(payload))
	for k, v := range WithoutPasscode(payload) {
		out[k] = v
	}
	for _, k := range llmInferenceContentKeys {
		delete(out, k)
	}
	return out, true
}

// A browser type action carries user-entered content, including credentials.
// It is needed for execution only and must not survive in diagnostics.
const CobrowseSession = "COBROWSE_SESSION"
const CobrowseTask = "COBROWSE_TASK"
const CobrowseTypeAction = "type"
const CobrowseTypeTextKey = "text"

const cobrowseTaskSetupPostureRefusal = `{"reason":"setup_posture","message":"job refused by node setup posture"}`

// A typed gate refusal may carry a safe fixed reason. Its message is never
// retained for browser tasks, even when the refusal is wrapped.
type safeDiagnosticRefusal interface{ SafeDiagnosticReason() string }

func cobrowseTaskSetupPosture(err error) bool {
	var refusal safeDiagnosticRefusal
	return errors.As(err, &refusal) && refusal.SafeDiagnosticReason() == "setup_posture"
}

const CobrowseKeyAction = "key"
const CobrowseKeyValueKey = "key"

// A fill action's fields hold every value it types or selects.
const CobrowseFillAction = "fill"
const CobrowseFillFieldsKey = "fields"

// CobrowseInputField returns the user content field for browser input actions.
// A sequence of printable key actions can spell a password or code just as a
// single type action can, so all key values are disposable after execution.
func CobrowseInputField(kind string, payload map[string]any) string {
	if kind != CobrowseSession {
		return ""
	}
	action, _ := payload["action"].(string)
	switch action {
	case CobrowseTypeAction:
		return CobrowseTypeTextKey
	case CobrowseKeyAction:
		return CobrowseKeyValueKey
	case CobrowseFillAction:
		return CobrowseFillFieldsKey
	default:
		return ""
	}
}

// Retained returns the payload a retained rendering (DLQ, logs, Job JSON and
// fmt output) may keep, and whether anything was dropped. When changed is
// true the caller must also drop the raw stream bytes, which hold the same
// fields. FILE_FETCH is handled separately: its whole payload is withheld.
func Retained(kind string, payload map[string]any) (map[string]any, bool) {
	if kind == CobrowseTask {
		// Goals, schemas, hints, and page context are task content, not logs.
		return map[string]any{}, true
	}
	if out, changed := withoutVNCInput(kind, payload); changed {
		return out, true
	}
	if out, changed := withoutLLMInferenceContent(kind, payload); changed {
		return out, true
	}
	if field := CobrowseInputField(kind, payload); field != "" {
		if _, ok := payload[field]; ok {
			out := make(map[string]any, len(payload))
			for k, v := range WithoutPasscode(payload) {
				if k != field {
					out[k] = v
				}
			}
			return out, true
		}
	}
	if kind == SessionSearch {
		if _, ok := payload[SessionQueryKey]; ok {
			out := make(map[string]any, len(payload))
			for k, v := range WithoutPasscode(payload) {
				if k != SessionQueryKey {
					out[k] = v
				}
			}
			return out, true
		}
	}
	if kind == LaneOperation {
		_, hasMessage := payload[LaneMessageKey]
		_, hasTicket := payload[LaneTicketKey]
		if hasMessage || hasTicket {
			out := make(map[string]any, len(payload))
			for k, v := range WithoutPasscode(payload) {
				if k != LaneMessageKey && k != LaneTicketKey {
					out[k] = v
				}
			}
			return out, true
		}
	}
	if kind == SessionTranscriptRead {
		if _, hasCursor := payload[TranscriptCursorKey]; hasCursor {
			out := make(map[string]any, len(payload))
			for k, v := range WithoutPasscode(payload) {
				if k != TranscriptCursorKey {
					out[k] = v
				}
			}
			return out, true
		}
	}
	if HasPasscode(payload) {
		return WithoutPasscode(payload), true
	}
	return payload, false
}

// OmitPayload identifies envelopes whose diagnostic forms must omit decoded
// payloads, original bytes and raw source fields. It never changes execution.
func OmitPayload(kind string) bool {
	return IsPrivatePayload(kind)
}

const MediaGenerate = "MEDIA_GENERATE"

const privateMediaDiagnostic = "MEDIA_GENERATE input diagnostics omitted"

// IsPrivateMedia classifies before execution parsing. Any inputs field is
// private, including nil/malformed values and already sealed execution inputs.
// Legacy text jobs without inputs retain their existing diagnostic behavior.
func IsPrivateMedia(kind string, payload map[string]any) bool {
	_, present := payload["inputs"]
	return kind == MediaGenerate && present
}

// Payload is for retention/diagnostics only, never execution or redispatch.
// It drops private file, container and media payloads entirely, and removes
// the node passcode from other jobs. Execution authority is never mutated.
func Payload(kind string, payload map[string]any) map[string]any {
	if IsPrivatePayload(kind) || IsPrivateMedia(kind, payload) {
		return nil
	}
	retained, _ := Retained(kind, payload)
	return retained
}

// Text omits private-media diagnostics entirely. Other jobs retain the existing
// reflected delivery-credential/passcode redaction and safe-reason behavior.
func Text(kind string, payload map[string]any, text string) string {
	if strings.HasPrefix(kind, "CONTAINER_") {
		return "typed container operation failed"
	}
	if kind == CobrowseTask {
		return "cobrowse task details redacted"
	}
	if IsPrivateMedia(kind, payload) {
		// Do not parse tokens or guess their escaping here. Before minting is
		// enabled, every private-media diagnostic must be static even if the
		// envelope/token is malformed or reflected through a quoted raw value.
		return privateMediaDiagnostic
	}
	if safe, ok := vncRedactionText(kind, payload); ok {
		return safe
	}
	if CobrowseInputField(kind, payload) != "" {
		// An error may quote or encode user input, so literal replacement is
		// insufficient. Retain no free-form text for an input action.
		return "cobrowse input action details redacted"
	}
	if IsPrivatePayload(kind) {
		if token, ok := payload["capability"].(string); ok && token != "" {
			text = replaceAll(text, token)
		}
		if rawURL, ok := payload["url"].(string); ok && rawURL != "" {
			text = replaceAll(text, rawURL)
		}
		if content, ok := payload["content"].(string); ok && content != "" {
			text = replaceAll(text, content)
		}
	}
	if kind == LaneOperation {
		if message, ok := payload[LaneMessageKey].(string); ok && message != "" {
			text = replaceAll(text, message)
		}
		if ticket, ok := payload[LaneTicketKey].(string); ok && ticket != "" {
			text = replaceAll(text, ticket)
		}
	}
	if kind == SessionTranscriptRead {
		if cursor, ok := payload[TranscriptCursorKey].(string); ok && cursor != "" {
			text = replaceAll(text, cursor)
		}
	}
	if kind == SessionSearch {
		if query, ok := payload[SessionQueryKey].(string); ok && query != "" {
			text = replaceAll(text, query)
		}
	}
	return redactPasscode(payload, text)
}

func replaceAll(text, secret string) string {
	return strings.ReplaceAll(text, secret, "[REDACTED]")
}

type redactedError struct {
	// Keep the original error behind an explicit projection, not a reflectable
	// interface field. fmt can traverse private wrapper fields without calling
	// nested Error/Format methods. errors.Is/As still unwrap the original value.
	unwrap func() error
	text   string
}

// DeliveryError hides decoder-owned details before a job kind is known. It
// preserves explicit errors.Is/As classification without retaining a raw error
// value in an ordinary reflectable field or calling its diagnostic formatter.
func DeliveryError(err error) error {
	return DeliveryErrorContext("", err)
}

// DeliveryErrorContext adds trusted route/status context without adding another
// unwrap layer. The prefix must never contain incoming payload/body details.
// Single-step Unwrap still returns the exact original decoder error.
func DeliveryErrorContext(prefix string, err error) error {
	if err == nil {
		return nil
	}
	text := "job delivery decode failed"
	if prefix != "" {
		text = prefix + ": " + text
	}
	return &redactedError{unwrap: func() error { return err }, text: text}
}

func (e *redactedError) Error() string { return e.text }

func (e *redactedError) Unwrap() error {
	if e.unwrap == nil {
		return nil
	}
	return e.unwrap()
}

// Error preserves classification/unwrapping and exposes only redacted text.
// StaticError is implemented by errors whose text is fixed by code and never
// carries payload data, such as a node posture refusal. Error keeps them as is,
// so a typed refusal reason survives on job types whose other errors are
// replaced wholesale.
type StaticError interface {
	error
	StaticText() bool
}

func Error(kind string, payload map[string]any, err error) error {
	if err == nil {
		return nil
	}
	if kind == CobrowseTask {
		if cobrowseTaskSetupPosture(err) {
			return &redactedError{unwrap: func() error { return err }, text: cobrowseTaskSetupPostureRefusal}
		}
		return &redactedError{unwrap: func() error { return err }, text: Text(kind, payload, "")}
	}
	if IsPrivateMedia(kind, payload) {
		return &redactedError{unwrap: func() error { return err }, text: privateMediaDiagnostic}
	}
	var static StaticError
	if errors.As(err, &static) && static.StaticText() {
		return err
	}
	if CobrowseInputField(kind, payload) != "" {
		return &redactedError{unwrap: func() error { return err }, text: safeCobrowseInputError(err)}
	}
	if safe := Text(kind, payload, err.Error()); safe != err.Error() {
		return &redactedError{unwrap: func() error { return err }, text: safe}
	}
	return err
}

func safeCobrowseInputError(err error) string {
	if incomplete, ok := platform.AsActionIncomplete(err); ok {
		copy := *incomplete
		copy.Cause = nil // A transport or page error may echo the input.
		if copy.Action != "type" && copy.Action != "key" {
			return "cobrowse input action details redacted"
		}
		if copy.Effects.Focused {
			copy.Effects.FocusTag = "field" // The page supplied the tag.
		}
		return copy.Error()
	}
	// A fill refusal is a field index and a fixed reason.
	var fillErr *platform.FillFieldError
	if errors.As(err, &fillErr) {
		return fillErr.Error()
	}
	for _, safe := range []error{
		platform.ErrHandedOff, platform.ErrNotStarted, platform.ErrTargetChanged,
		platform.ErrPageRefused, platform.ErrSelectorTooLong, platform.ErrTypeEmptyText,
	} {
		if errors.Is(err, safe) {
			return safe.Error()
		}
	}
	// These parser refusals are fixed literals and contain no payload values.
	switch err.Error() {
	case "type requires a 'session_id' field",
		"type 'clear' must be true or false",
		"type requires a 'text' field (empty text is allowed only with clear)",
		"key requires session_id and key":
		return err.Error()
	}
	return "cobrowse input action details redacted"
}

// SafeCobrowseInputError is the fixed refusal or effects-only rendering for
// an input action returned as structured partial success rather than an error.
func SafeCobrowseInputError(err error) string { return safeCobrowseInputError(err) }

// FailureData keeps only a sanitized error for credential-bearing jobs.
func FailureData(kind string, payload map[string]any, err error, data map[string]any) map[string]any {
	message := "job failed"
	if err != nil {
		message = Error(kind, payload, err).Error()
	}
	fields := map[string]any{"error": message}
	if kind == CobrowseTask {
		if cobrowseTaskSetupPosture(err) {
			fields["reason"] = "setup_posture"
		}
		if terminal, ok := data["terminal_failure"].(bool); ok {
			fields["terminal_failure"] = terminal
		}
		return fields
	}
	if _, _, ok := vncInput(kind, payload); ok {
		// Keep the runner's fixed terminal marker without accepting arbitrary
		// handler data, which could echo the input in another field.
		if terminal, ok := data["terminal_failure"].(bool); ok {
			fields["terminal_failure"] = terminal
		}
		return fields
	}
	if CobrowseInputField(kind, payload) != "" {
		// Keep the runner's fixed terminal marker without accepting arbitrary
		// handler data, which could echo the input in another field.
		if terminal, ok := data["terminal_failure"].(bool); ok {
			fields["terminal_failure"] = terminal
		}
		return fields
	}
	if !IsPrivatePayload(kind) && !IsPrivateMedia(kind, payload) {
		for key, value := range data {
			fields[key] = value
		}
	}
	return fields
}
