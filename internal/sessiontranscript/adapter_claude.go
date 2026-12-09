package sessiontranscript

import "encoding/json"

// Claude Code appends one JSON object per line to
// projects/<slug>/<session id>.jsonl. Only user and assistant lines carry
// conversation; every other type is metadata. Thinking blocks are never read
// into a turn.
var claudeAdapter = &adapter{
	harness:   "claude",
	tag:       "claude/1",
	tested:    "2.x",
	parse:     parseClaude,
	supported: claudeSupported,
}

func claudeSupported(v string) bool { return majorVersion(v) == 2 }

type claudeLine struct {
	Type        string `json:"type"`
	UUID        string `json:"uuid"`
	Timestamp   string `json:"timestamp"`
	Version     string `json:"version"`
	IsMeta      bool   `json:"isMeta"`
	IsSidechain bool   `json:"isSidechain"`
	Message     struct {
		ID      string          `json:"id"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
}

func parseClaude(line []byte) (rawTurn, outcome) {
	var l claudeLine
	// Decode the cheap envelope first so an unrelated line type never costs a
	// failure.
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &probe) != nil {
		return rawTurn{}, outIgnore
	}
	if probe.Type != "user" && probe.Type != "assistant" {
		return rawTurn{}, outIgnore
	}
	if json.Unmarshal(line, &l) != nil {
		return rawTurn{}, outShape
	}
	if l.IsMeta || l.IsSidechain {
		return rawTurn{}, outIgnore
	}
	r := rawTurn{at: l.Timestamp, messageID: l.Message.ID}
	if r.messageID == "" {
		r.messageID = l.UUID
	}
	r.role = l.Type
	var s string
	if json.Unmarshal(l.Message.Content, &s) == nil {
		r.text = s
	} else {
		var blocks []claudeBlock
		if json.Unmarshal(l.Message.Content, &blocks) != nil {
			return rawTurn{}, outShape
		}
		var texts []string
		for _, b := range blocks {
			switch b.Type {
			case "text":
				texts = append(texts, b.Text)
			case "tool_use":
				r.calls = append(r.calls, callText(b.Name, b.Input))
			case "tool_result":
				body, _ := textOf(b.Content, "text")
				r.results = append(r.results, toolText(body))
			}
			// thinking, redacted_thinking, images and unknown blocks are dropped.
		}
		r.text = joinNonEmpty(texts)
	}
	if r.role == "user" && r.text == "" && len(r.results) > 0 {
		r.role = "tool"
	}
	if r.text == "" && len(r.calls) == 0 && len(r.results) == 0 {
		return rawTurn{}, outIgnore
	}
	if l.Version != "" && !claudeSupported(l.Version) {
		return r, outVersion
	}
	return r, outTurn
}

func joinNonEmpty(parts []string) string {
	out := ""
	for _, p := range parts {
		if p == "" {
			continue
		}
		if out != "" {
			out += "\n"
		}
		out += p
	}
	return out
}
