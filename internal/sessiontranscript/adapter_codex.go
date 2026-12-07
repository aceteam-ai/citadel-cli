package sessiontranscript

import (
	"encoding/json"
	"strings"
)

// Codex writes sessions/YYYY/MM/DD/rollout-*.jsonl. The first line is a
// session_meta record that names the CLI version. Only response_item
// messages and tool call records become turns; mirrored event_msg records
// and reasoning items are ignored so nothing appears twice or leaks thought.
var codexAdapter = &adapter{
	harness: "codex",
	tag:     "codex/1",
	tested:  "0.x",
	parse:   parseCodex,
	head: func(line []byte) string {
		var l struct {
			Type    string `json:"type"`
			Payload struct {
				CLIVersion string `json:"cli_version"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &l) != nil || l.Type != "session_meta" {
			return ""
		}
		return l.Payload.CLIVersion
	},
	supported: func(v string) bool {
		return majorVersion(v) == 0
	},
}

type codexLine struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type codexPayload struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	Content   json.RawMessage `json:"content"`
	Action    json.RawMessage `json:"action"`
}

// injected markers: context the harness adds to the first user message.
var codexInjected = []string{"<environment_context>", "<user_instructions>", "<user_info>"}

func parseCodex(line []byte) (rawTurn, outcome) {
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &probe) != nil || probe.Type != "response_item" {
		return rawTurn{}, outIgnore
	}
	var l codexLine
	if json.Unmarshal(line, &l) != nil {
		return rawTurn{}, outShape
	}
	var p codexPayload
	if json.Unmarshal(l.Payload, &p) != nil {
		return rawTurn{}, outShape
	}
	r := rawTurn{at: l.Timestamp, messageID: p.ID}
	if r.messageID == "" {
		r.messageID = p.CallID
	}
	switch p.Type {
	case "message":
		if p.Role != "user" && p.Role != "assistant" {
			return rawTurn{}, outIgnore
		}
		text, ok := textOf(p.Content, "input_text", "output_text")
		if !ok {
			return rawTurn{}, outShape
		}
		trimmed := strings.TrimSpace(text)
		for _, marker := range codexInjected {
			if strings.HasPrefix(trimmed, marker) {
				return rawTurn{}, outIgnore
			}
		}
		if text == "" {
			return rawTurn{}, outIgnore
		}
		r.role, r.text = p.Role, text
	case "function_call", "custom_tool_call":
		args := p.Arguments
		if len(args) == 0 {
			args = p.Input
		}
		r.role = "assistant"
		r.calls = []string{p.Name + " " + argumentText(args)}
	case "local_shell_call":
		r.role = "assistant"
		r.calls = []string{"shell " + compactJSON(p.Action)}
	case "function_call_output", "custom_tool_call_output":
		r.role = "tool"
		r.results = []string{outputText(p.Output)}
	default:
		// reasoning and everything else are dropped on purpose.
		return rawTurn{}, outIgnore
	}
	return r, outTurn
}

func argumentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return compactJSON(raw)
}

func outputText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Output  string `json:"output"`
		Content string `json:"content"`
	}
	if json.Unmarshal(raw, &o) == nil {
		return o.Output + o.Content
	}
	return ""
}
