package sessiontranscript

import (
	"bytes"
	"encoding/json"
)

// pi appends one JSON object per line to
// <agent dir>/sessions/--<encoded cwd>--/<timestamp>_<session id>.jsonl
// (SessionManager). The shapes were taken from the public pi source at release
// v1.7.0 (commit fb0fe823539f6d04850f6e34748c01f01f212e1f), package
// packages/coding-agent: docs/session-format.md, docs/message-types.md and
// src/core/session-manager.ts. No real session file was read; see
// docs/pi-session-store.md.
//
// The first line is a header that carries the session schema version. Every
// later line is an entry; only `message` entries carry conversation, and only
// the roles user, assistant, toolResult and bashExecution become turns.
// Reasoning (`thinking` blocks and their signatures), image data, a tool
// result's `details`, usage, system prompt messages, extension messages,
// summaries and every other entry type are never decoded into a turn. The file
// is a tree stored in file order, so turns from a branch that was left still
// appear.
var piAdapter = &adapter{
	harness:   "pi",
	tag:       "pi/1",
	tested:    "1.7.x",
	parse:     parsePi,
	head:      piHead,
	supported: piSupported,
}

// piSchemaSource names the release the mapping follows. Fixtures under
// testdata/pi record the same value.
const piSchemaSource = "pi v1.7.0 fb0fe823539f6d04850f6e34748c01f01f212e1f"

// piSessionVersion is the header schema version this mapping was written for
// (CURRENT_SESSION_VERSION in session-manager.ts).
const piSessionVersion = "3"

func piSupported(v string) bool { return v == piSessionVersion }

// piHead reads the schema version from the header line. The version is only
// there, so the answer is cached by the reader. A first line that is not a
// complete JSON object is no verdict (a header still being written); a first
// line that is not a session header, or whose version is not a number, is an
// unknown schema. A header with no version is the legacy version 1.
func piHead(line []byte) string {
	var h struct {
		Type    string          `json:"type"`
		Version json.RawMessage `json:"version"`
	}
	if json.Unmarshal(line, &h) != nil {
		return ""
	}
	if h.Type != "session" {
		return "unknown"
	}
	v := bytes.TrimSpace(h.Version)
	if len(v) == 0 || string(v) == "null" {
		return "1"
	}
	var n json.Number
	if json.Unmarshal(v, &n) != nil {
		return "unknown"
	}
	return n.String()
}

type piRecord struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Message   *struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
		// bashExecution
		Command            json.RawMessage `json:"command"`
		Output             *string         `json:"output"`
		ExcludeFromContext json.RawMessage `json:"excludeFromContext"`
	} `json:"message"`
}

// piBlock is the part of a content block a turn needs. The fields that carry
// reasoning, signatures and image data are deliberately absent.
type piBlock struct {
	Type      string          `json:"type"`
	Text      *string         `json:"text"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func parsePi(line []byte) (rawTurn, outcome) {
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &probe) != nil {
		// pi writes every line whole, as one JSON object. A line that does not
		// decode (malformed, or nested past the decoder's depth limit) may be a
		// message, so it degrades the page instead of vanishing silently.
		if len(bytes.TrimSpace(line)) == 0 {
			return rawTurn{}, outIgnore
		}
		return rawTurn{}, outShape
	}
	if probe.Type != "message" {
		return rawTurn{}, outIgnore
	}
	var e piRecord
	if json.Unmarshal(line, &e) != nil || e.Message == nil {
		return rawTurn{}, outShape
	}
	msg := e.Message
	r := rawTurn{at: e.Timestamp, messageID: e.ID}
	switch msg.Role {
	case "user":
		text, ok := piContentText(msg.Content)
		if !ok {
			return rawTurn{}, outShape
		}
		r.role, r.text = "user", text
	case "assistant":
		var blocks []piBlock
		if json.Unmarshal(msg.Content, &blocks) != nil {
			return rawTurn{}, outShape
		}
		r.role = "assistant"
		var texts []string
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if b.Text != nil && *b.Text != "" {
					texts = append(texts, *b.Text)
				}
			case "toolCall":
				name := b.Name
				if name == "" {
					name = "tool"
				}
				r.calls = append(r.calls, callText(name, b.Arguments))
			}
			// thinking and every unknown block type are dropped.
		}
		r.text = joinNonEmpty(texts)
	case "toolResult":
		text, ok := piContentText(msg.Content)
		if !ok {
			return rawTurn{}, outShape
		}
		r.role = "tool"
		if text != "" {
			r.results = []string{toolText(text)}
		}
	case "bashExecution":
		// A command the user ran directly. "!!" keeps it out of the model's
		// context and so out of this reader too.
		if t := bytes.TrimSpace(msg.ExcludeFromContext); string(t) == "true" {
			return rawTurn{}, outIgnore
		}
		var cmd string
		if json.Unmarshal(msg.Command, &cmd) != nil || msg.Output == nil {
			return rawTurn{}, outShape
		}
		r.role = "tool"
		r.calls = []string{callText("bash", msg.Command)}
		if *msg.Output != "" {
			r.results = []string{toolText(*msg.Output)}
		}
	default:
		// system, custom, branchSummary, compactionSummary and any role an
		// extension host adds are not conversation.
		return rawTurn{}, outIgnore
	}
	if r.text == "" && len(r.calls) == 0 && len(r.results) == 0 {
		return rawTurn{}, outIgnore
	}
	return r, outTurn
}

// piContentText extracts the text blocks of a user or tool result content value:
// either a string or a list of text and image blocks. Image blocks hold base64
// data and are never read.
func piContentText(raw json.RawMessage) (string, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var blocks []piBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return "", false
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != nil && *b.Text != "" {
			parts = append(parts, *b.Text)
		}
	}
	return joinNonEmpty(parts), true
}
