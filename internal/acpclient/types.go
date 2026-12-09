// Package acpclient is a bounded JSON-RPC 2.0 client for the stdio form of the
// Agent Client Protocol (ACP), written from the public protocol description.
//
// Messages are newline-delimited JSON on the child's stdout and stdin. The
// client never trusts what the agent sends: every line is size-capped before it
// is buffered, an oversized or malformed line is refused (counted and reported
// through Options.OnRefused) and reading continues with the next line, an
// unknown request is answered with a method-not-found error so the agent cannot
// hang on it, and nothing here panics on hostile input. Only the subset needed
// to drive a turn-based session is typed: initialize, session/new,
// session/prompt, session/cancel, the session/update notification and the
// session/request_permission request. A session/update kind this package does
// not know is reported as KindOther, never as an error.
//
// The package opens no listener and starts no process; the caller owns both
// ends of the stream.
package acpclient

import (
	"encoding/json"
	"fmt"
)

// Wire constants.
const (
	JSONRPCVersion = "2.0"
	// ProtocolVersion is the only ACP major version this client speaks.
	ProtocolVersion = 1
	// MaxLineBytes caps one message in either direction.
	MaxLineBytes = 1 << 20
	// MaxInflightRequests caps agent-to-client requests being handled at once.
	MaxInflightRequests = 8
	// MaxTextBytes caps any text lifted out of an update.
	MaxTextBytes = 4096
)

// JSON-RPC error codes this package emits.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
	CodeBusy           = -32000
)

// RPCError is a JSON-RPC error object. It is also the error a Call returns when
// the agent answers with one.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("acp error %d: %s", e.Code, truncate(e.Message, 256))
}

// Info names a client or an agent.
type Info struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// FSCapabilities is the file-system capability block. This client advertises
// none of them, so an agent never sends it an fs request.
type FSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

// ClientCapabilities is what the client offers the agent.
type ClientCapabilities struct {
	FS       FSCapabilities `json:"fs"`
	Terminal bool           `json:"terminal"`
}

// InitializeParams is the initialize request.
type InitializeParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
	ClientInfo         Info               `json:"clientInfo"`
}

// InitializeResult is the initialize response. Capability and auth blocks are
// kept raw: this client acts on none of them.
type InitializeResult struct {
	ProtocolVersion   int             `json:"protocolVersion"`
	AgentCapabilities json.RawMessage `json:"agentCapabilities,omitempty"`
	AgentInfo         *Info           `json:"agentInfo,omitempty"`
	AuthMethods       json.RawMessage `json:"authMethods,omitempty"`
}

// NewSessionParams is the session/new request. McpServers is always sent as an
// empty array (a nil slice would marshal to null).
type NewSessionParams struct {
	Cwd        string            `json:"cwd"`
	McpServers []json.RawMessage `json:"mcpServers"`
}

// NewSessionResult is the session/new response.
type NewSessionResult struct {
	SessionID string `json:"sessionId"`
}

// ContentBlock is a content block; only text is sent.
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// PromptParams is the session/prompt request.
type PromptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
}

// PromptResult is the session/prompt response.
type PromptResult struct {
	StopReason string `json:"stopReason"`
}

// CancelParams is the session/cancel notification.
type CancelParams struct {
	SessionID string `json:"sessionId"`
}

// Permission option kinds.
const (
	OptionAllowOnce    = "allow_once"
	OptionAllowAlways  = "allow_always"
	OptionRejectOnce   = "reject_once"
	OptionRejectAlways = "reject_always"
)

// Permission outcomes.
const (
	OutcomeCancelled = "cancelled"
	OutcomeSelected  = "selected"
)

// ToolCall is the tool-call block of a permission request or update. Fields are
// bounded copies; the raw payload is never retained.
type ToolCall struct {
	ToolCallID string `json:"toolCallId"`
	Title      string `json:"title,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Status     string `json:"status,omitempty"`
}

// PermissionOption is one choice offered with a permission request.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind"`
}

// PermissionRequest is the session/request_permission request.
type PermissionRequest struct {
	SessionID string             `json:"sessionId"`
	ToolCall  ToolCall           `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// maxPermissionOptions bounds the option list read from an agent.
const maxPermissionOptions = 16

// ParsePermissionRequest decodes and bounds a session/request_permission
// request. Text fields are truncated; an option without an id or kind is
// dropped; a request with no session id or tool call id is refused.
func ParsePermissionRequest(params json.RawMessage) (PermissionRequest, error) {
	var in PermissionRequest
	if err := json.Unmarshal(params, &in); err != nil {
		return PermissionRequest{}, fmt.Errorf("permission request is not valid: %w", err)
	}
	if in.SessionID == "" || in.ToolCall.ToolCallID == "" {
		return PermissionRequest{}, fmt.Errorf("permission request lacks a session or tool call id")
	}
	out := PermissionRequest{SessionID: truncate(in.SessionID, 128), ToolCall: ToolCall{
		ToolCallID: truncate(in.ToolCall.ToolCallID, 128), Title: truncate(in.ToolCall.Title, 256),
		Kind: truncate(in.ToolCall.Kind, 32), Status: truncate(in.ToolCall.Status, 32),
	}}
	for _, o := range in.Options {
		if o.OptionID == "" || o.Kind == "" || len(out.Options) >= maxPermissionOptions {
			continue
		}
		out.Options = append(out.Options, PermissionOption{
			OptionID: truncate(o.OptionID, 128), Name: truncate(o.Name, 128), Kind: truncate(o.Kind, 32),
		})
	}
	return out, nil
}

// PermissionResponse is the result of session/request_permission.
type PermissionResponse struct {
	Outcome PermissionOutcome `json:"outcome"`
}

// PermissionOutcome is the chosen outcome: cancelled, or selected with an id.
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

// Selected answers a permission request with one of the offered options.
func Selected(optionID string) PermissionResponse {
	return PermissionResponse{Outcome: PermissionOutcome{Outcome: OutcomeSelected, OptionID: optionID}}
}

// Cancelled answers a permission request with the cancelled outcome.
func Cancelled() PermissionResponse {
	return PermissionResponse{Outcome: PermissionOutcome{Outcome: OutcomeCancelled}}
}

// truncate cuts s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
