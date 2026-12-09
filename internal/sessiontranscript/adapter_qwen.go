package sessiontranscript

import (
	"bytes"
	"encoding/json"
)

// Qwen Code appends one JSON object per line to
// .qwen/projects/<slug>/chats/<session id>.jsonl (ChatRecordingService). The
// record shapes were taken from the public qwen-code source at release
// v0.29.5 (commit a0e171c6590aee49c8f4301c77daabe8f466e959), file
// packages/core/src/services/chatRecordingService.ts, interface ChatRecord.
// The ChatRecord shape is the same at v0.29.2. No real session file was read.
//
// Only `user`, `assistant` and `tool_result` records carry conversation; every
// `system` record (compression checkpoints, telemetry, titles, snapshots) is
// metadata. Conversation lives in message.parts, a list of API parts: `text`,
// `functionCall`, `functionResponse`. A part flagged `thought` is reasoning and
// is never read. Everything else on a record (usageMetadata, toolCallResult
// display payloads, systemPayload, inline data) is never decoded into a turn.
// Records land in file order, so a branch that was rewound still appears.
var qwenAdapter = &adapter{
	harness:   "qwen",
	tag:       "qwen/1",
	tested:    "0.29.x",
	parse:     parseQwen,
	supported: qwenSupported,
}

// qwenSchemaSource names the release the mapping follows. Fixtures under
// testdata/qwen record the same value.
const qwenSchemaSource = "qwen-code v0.29.5 a0e171c6590aee49c8f4301c77daabe8f466e959"

// qwenSupported admits the 0.x release line. The CLI writes "unknown" when it
// cannot read its own version, which is not a version this mapping was checked
// against.
func qwenSupported(v string) bool { return majorVersion(v) == 0 }

type qwenRecord struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	Provenance  string `json:"provenance"`
	UUID        string `json:"uuid"`
	Timestamp   string `json:"timestamp"`
	Version     string `json:"version"`
	IsSidechain bool   `json:"isSidechain"`
	AgentID     string `json:"agentId"`
	Message     *struct {
		Parts json.RawMessage `json:"parts"`
	} `json:"message"`
}

type qwenPart struct {
	Text         *string         `json:"text"`
	Thought      json.RawMessage `json:"thought"`
	FunctionCall *struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		Response json.RawMessage `json:"response"`
	} `json:"functionResponse"`
}

// qwenThought reports whether a part is reasoning. Any value other than a
// literal false counts, so an unexpected shape is dropped rather than shown.
func qwenThought(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && string(t) != "false"
}

func parseQwen(line []byte) (rawTurn, outcome) {
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &probe) != nil {
		return rawTurn{}, outIgnore
	}
	switch probe.Type {
	case "user", "assistant", "tool_result":
	default:
		return rawTurn{}, outIgnore
	}
	var l qwenRecord
	if json.Unmarshal(line, &l) != nil {
		return rawTurn{}, outShape
	}
	if l.IsSidechain || l.AgentID != "" {
		return rawTurn{}, outIgnore
	}
	// A closed set of human-visible record kinds. Notifications, cron,
	// background-task, goal and agent records are injected by the harness.
	switch l.Type {
	case "user":
		if (l.Subtype != "" && l.Subtype != "mid_turn_user_message") ||
			(l.Provenance != "" && l.Provenance != "real_user" && l.Provenance != "mod_prompt") {
			return rawTurn{}, outIgnore
		}
	case "assistant":
		if l.Subtype != "" || (l.Provenance != "" && l.Provenance != "assistant_output") {
			return rawTurn{}, outIgnore
		}
	case "tool_result":
		if l.Subtype != "" && l.Subtype != "code_mode_tool_result" {
			return rawTurn{}, outIgnore
		}
	}
	if l.Message == nil || len(l.Message.Parts) == 0 {
		return rawTurn{}, outIgnore
	}
	var parts []qwenPart
	if json.Unmarshal(l.Message.Parts, &parts) != nil {
		return rawTurn{}, outShape
	}
	r := rawTurn{at: l.Timestamp, messageID: l.UUID, role: l.Type}
	var texts []string
	for _, p := range parts {
		if qwenThought(p.Thought) {
			continue
		}
		if p.Text != nil && *p.Text != "" {
			texts = append(texts, *p.Text)
		}
		if p.FunctionCall != nil {
			name := p.FunctionCall.Name
			if name == "" {
				name = "tool"
			}
			r.calls = append(r.calls, callText(name, p.FunctionCall.Args))
		}
		if p.FunctionResponse != nil {
			r.results = append(r.results, toolText(qwenResponseText(p.FunctionResponse.Response)))
		}
	}
	r.text = joinNonEmpty(texts)
	switch r.role {
	case "tool_result":
		r.role = "tool"
		// A result record is tool output; stray text parts are part of it.
		if r.text != "" {
			r.results = append(r.results, toolText(r.text))
			r.text = ""
		}
	case "user":
		if r.text == "" && len(r.results) > 0 {
			r.role = "tool"
		}
	}
	if r.text == "" && len(r.calls) == 0 && len(r.results) == 0 {
		return rawTurn{}, outIgnore
	}
	if l.Version != "" && !qwenSupported(l.Version) {
		return r, outVersion
	}
	return r, outTurn
}

// qwenResponseText renders a functionResponse.response. The tool scheduler
// writes {"output": "<text>"}. Any other shape is rendered as the JSON it is,
// and toolText redacts it structurally.
func qwenResponseText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Output *string `json:"output"`
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) == nil && len(keys) == 1 && json.Unmarshal(raw, &o) == nil && o.Output != nil {
		return *o.Output
	}
	return string(raw)
}
