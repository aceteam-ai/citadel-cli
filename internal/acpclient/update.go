package acpclient

import (
	"encoding/json"
	"fmt"
)

// UpdateKind is the closed set of session/update kinds a caller handles.
type UpdateKind string

// Update kinds. Anything the agent sends that is not one of the first five is
// KindOther.
const (
	KindMessage  UpdateKind = "message"
	KindThought  UpdateKind = "thought"
	KindToolCall UpdateKind = "tool_call"
	KindToolDone UpdateKind = "tool_update"
	KindPlan     UpdateKind = "plan"
	KindOther    UpdateKind = "other"
)

// Update is a bounded view of one session/update notification.
type Update struct {
	SessionID string
	Kind      UpdateKind
	// RawKind is the agent's own discriminator, truncated, for KindOther.
	RawKind     string
	Text        string
	ToolCallID  string
	Title       string
	ToolKind    string
	Status      string
	PlanEntries int
}

// maxPlanEntries bounds how many plan entries are counted.
const maxPlanEntries = 1024

type updateBody struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		SessionUpdate string `json:"sessionUpdate"`
		Content       *struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		ToolCallID string            `json:"toolCallId"`
		Title      string            `json:"title"`
		Kind       string            `json:"kind"`
		Status     string            `json:"status"`
		Entries    []json.RawMessage `json:"entries"`
	} `json:"update"`
}

// ParseUpdate decodes the params of a session/update notification. A kind it
// does not know is not an error: it comes back as KindOther. Only params that
// are not an object with an update discriminator are refused.
func ParseUpdate(params json.RawMessage) (Update, error) {
	var b updateBody
	if err := json.Unmarshal(params, &b); err != nil {
		return Update{}, fmt.Errorf("session/update params are not valid: %w", err)
	}
	if b.Update.SessionUpdate == "" {
		return Update{}, fmt.Errorf("session/update has no update kind")
	}
	u := Update{SessionID: truncate(b.SessionID, 128), Kind: KindOther, RawKind: sanitizeKind(b.Update.SessionUpdate)}
	text := ""
	if c := b.Update.Content; c != nil && c.Type == "text" {
		text = truncate(c.Text, MaxTextBytes)
	}
	switch b.Update.SessionUpdate {
	case "agent_message_chunk":
		u.Kind, u.Text = KindMessage, text
	case "agent_thought_chunk":
		u.Kind, u.Text = KindThought, text
	case "tool_call":
		u.Kind = KindToolCall
	case "tool_call_update":
		u.Kind = KindToolDone
	case "plan":
		u.Kind = KindPlan
		u.PlanEntries = len(b.Update.Entries)
		if u.PlanEntries > maxPlanEntries {
			u.PlanEntries = maxPlanEntries
		}
	}
	if u.Kind == KindToolCall || u.Kind == KindToolDone {
		u.ToolCallID = truncate(b.Update.ToolCallID, 128)
		u.Title = truncate(b.Update.Title, 256)
		u.ToolKind = truncate(b.Update.Kind, 32)
		u.Status = truncate(b.Update.Status, 32)
	}
	return u, nil
}

// sanitizeKind keeps a discriminator printable and short; it is only ever
// displayed.
func sanitizeKind(s string) string {
	s = truncate(s, 64)
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c < 0x7f {
			out = append(out, c)
		} else {
			out = append(out, '?')
		}
	}
	return string(out)
}
