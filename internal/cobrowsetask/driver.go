package cobrowsetask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const DefaultMaxSteps = 40

var ErrNeedsHuman = errors.New("browser needs human control")

// Browser is the existing session manager's read-only task surface. The live
// adapter must keep its normal URL policy and human handoff checks in force.
type Browser interface {
	Start(context.Context, string) (string, error)
	Snapshot(context.Context, string) (Snapshot, error)
	Navigate(context.Context, string, string) error
	Extract(context.Context, string, string) (string, error)
	// Scroll moves the page viewport vertically by dy CSS pixels.
	Scroll(context.Context, string, float64) error
}

type StepRequest struct {
	Goal     string          `json:"goal"`
	Schema   json.RawMessage `json:"output_schema"`
	Snapshot Snapshot        `json:"snapshot"`
	History  []Step          `json:"history"`
	Hint     string          `json:"hint,omitempty"`
}

// Model returns one plain JSON action and the token count when reported.
type Model interface {
	Next(context.Context, StepRequest) ([]byte, int, error)
}

type Input struct {
	Goal         string          `json:"goal"`
	OutputSchema json.RawMessage `json:"output_schema"`
	SessionID    string          `json:"session_id,omitempty"`
	StartURL     string          `json:"start_url,omitempty"`
	Mode         string          `json:"mode,omitempty"`
	MaxSteps     int             `json:"max_steps,omitempty"`
	Model        string          `json:"model,omitempty"`
	Hint         string          `json:"hint,omitempty"`
}

type Step struct {
	Action      string `json:"action"`
	URL         string `json:"url"`
	MS          int64  `json:"ms"`
	Observation string `json:"observation,omitempty"`
}

type Response struct {
	Status       string          `json:"status"`
	SessionID    string          `json:"session_id,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	Steps        []Step          `json:"steps"`
	Screenshots  []string        `json:"screenshots"`
	LastSnapshot *Snapshot       `json:"last_snapshot,omitempty"`
	Model        string          `json:"model"`
	Tokens       int             `json:"tokens"`
	WallMS       int64           `json:"wall_ms"`
	Reason       string          `json:"reason,omitempty"`
}

// Run executes only the decoded read-only action set. Browser navigation and
// extraction still pass through the session manager's own guards.
func Run(ctx context.Context, input Input, browser Browser, model Model) (out Response, err error) {
	started := time.Now()
	out = Response{Status: "failed", Steps: []Step{}, Screenshots: []string{}, Model: input.Model}
	defer func() { out.WallMS = time.Since(started).Milliseconds() }()
	if browser == nil || model == nil || strings.TrimSpace(input.Goal) == "" || len(input.Goal) > 4096 ||
		(input.SessionID == "") == (input.StartURL == "") || (input.Mode != "" && input.Mode != "read_only") ||
		input.MaxSteps < 0 || input.MaxSteps > 80 || len(input.Hint) > 2048 {
		return out, errors.New("invalid cobrowse task input")
	}
	schema, err := CompileResultSchema(input.OutputSchema)
	if err != nil {
		return out, err
	}
	if input.MaxSteps == 0 {
		input.MaxSteps = DefaultMaxSteps
	}
	out.SessionID = input.SessionID
	if out.SessionID == "" {
		out.SessionID, err = browser.Start(ctx, input.StartURL)
		if err != nil {
			return out, fmt.Errorf("start browser session: %w", err)
		}
	}
	var priorAction, priorSnapshot string
	unchanged := 0
	for step := 0; step < input.MaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		snapshot, err := browser.Snapshot(ctx, out.SessionID)
		if errors.Is(err, ErrNeedsHuman) {
			out.Status, out.Reason = "needs_human", "browser requires human control"
			return out, nil
		}
		if err != nil {
			return out, fmt.Errorf("read browser snapshot: %w", err)
		}
		snapshot = CompactSnapshot(snapshot)
		out.LastSnapshot = &snapshot
		fingerprint, _ := json.Marshal(snapshot)
		if string(fingerprint) == priorSnapshot {
			unchanged++
		} else {
			unchanged = 0
		}
		if unchanged >= 3 {
			out.Status, out.Reason = "needs_guidance", "page did not change after three steps"
			return out, nil
		}
		priorSnapshot = string(fingerprint)
		history := out.Steps
		if len(history) > 6 {
			history = history[len(history)-6:]
		}
		request := StepRequest{Goal: input.Goal, Schema: input.OutputSchema, Snapshot: snapshot, History: history, Hint: input.Hint}
		var action Action
		for attempt := 0; attempt < 2; attempt++ {
			raw, tokens, modelErr := model.Next(ctx, request)
			if modelErr != nil {
				return out, fmt.Errorf("local model step: %w", modelErr)
			}
			if tokens > 0 {
				out.Tokens += tokens
			}
			action, err = DecodeAction(raw)
			if err == nil {
				break
			}
		}
		if err != nil {
			out.Status, out.Reason = "needs_guidance", "model returned two invalid actions"
			return out, nil
		}
		actionJSON, _ := json.Marshal(action)
		if string(actionJSON) == priorAction {
			out.Status, out.Reason = "needs_guidance", "model repeated the same action"
			return out, nil
		}
		priorAction = string(actionJSON)
		if action.Kind == "done" {
			if err := schema.Validate(action.Result); err != nil {
				out.Status, out.Reason = "needs_guidance", "model result did not match output schema"
				return out, nil
			}
			out.Status, out.Result, out.LastSnapshot = "done", action.Result, nil
			return out, nil
		}
		if action.Kind == "stuck" {
			out.Status, out.Reason = "needs_guidance", action.Reason
			return out, nil
		}
		tick := time.Now()
		trace := Step{Action: action.Kind, URL: snapshot.URL}
		switch action.Kind {
		case "navigate":
			err = browser.Navigate(ctx, out.SessionID, action.URL)
		case "extract":
			trace.Observation, err = browser.Extract(ctx, out.SessionID, action.Selector)
			trace.Observation = cleanText(trace.Observation, 2048)
		case "read":
			trace.Observation = cleanText(snapshot.Text, 2048)
		case "scroll":
			err = browser.Scroll(ctx, out.SessionID, *action.DY)
		}
		if errors.Is(err, ErrNeedsHuman) {
			out.Status, out.Reason = "needs_human", "browser requires human control"
			return out, nil
		}
		if err != nil {
			return out, fmt.Errorf("browser task step: %w", err)
		}
		trace.MS = time.Since(tick).Milliseconds()
		out.Steps = append(out.Steps, trace)
	}
	out.Status, out.Reason = "needs_guidance", "step limit reached"
	return out, nil
}
