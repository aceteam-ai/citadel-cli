// Package cobrowsetask defines the bounded read-only protocol for a node-local
// browser task. Browser execution and model transport are wired separately.
package cobrowsetask

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

const (
	MaxActionBytes = 16 << 10
	MaxSchemaBytes = 32 << 10
	MaxResultBytes = 64 << 10
	// MaxScrollDelta bounds one scroll step in CSS pixels.
	MaxScrollDelta = 10000
)

// Action is one model-selected browser step. Read-only v1 has no click, type,
// key, script, or submit action, regardless of what the model asks for.
// Scroll moves the viewport with a wheel event; it never clicks.
type Action struct {
	Kind     string          `json:"action"`
	URL      string          `json:"url,omitempty"`
	Selector string          `json:"selector,omitempty"`
	DY       *float64        `json:"dy,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Reason   string          `json:"reason,omitempty"`
}

// DecodeAction accepts exactly one JSON object and validates its fields before
// the driver can dispatch anything to a browser. Model text is untrusted.
func DecodeAction(raw []byte) (Action, error) {
	var action Action
	if len(raw) == 0 || len(raw) > MaxActionBytes {
		return action, errors.New("model action is empty or too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&action); err != nil {
		return Action{}, fmt.Errorf("decode model action: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return Action{}, errors.New("model action must be one JSON object")
	}
	action.Kind = strings.TrimSpace(action.Kind)
	if action.Kind != "scroll" && action.DY != nil {
		return Action{}, errors.New("dy is only allowed on scroll")
	}
	switch action.Kind {
	case "navigate":
		if action.Selector != "" || len(action.Result) != 0 || action.Reason != "" {
			return Action{}, errors.New("navigate has unrelated fields")
		}
		u, err := url.Parse(action.URL)
		if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			return Action{}, errors.New("navigate requires an absolute HTTP URL without credentials")
		}
	case "read":
		if action.URL != "" || action.Selector != "" || len(action.Result) != 0 || action.Reason != "" {
			return Action{}, errors.New("read has unrelated fields")
		}
	case "extract":
		if action.URL != "" || len(action.Result) != 0 || action.Reason != "" || len(action.Selector) > 512 {
			return Action{}, errors.New("extract has invalid fields")
		}
	case "scroll":
		if action.URL != "" || action.Selector != "" || len(action.Result) != 0 || action.Reason != "" {
			return Action{}, errors.New("scroll has unrelated fields")
		}
		if action.DY == nil || math.IsNaN(*action.DY) || math.IsInf(*action.DY, 0) ||
			*action.DY == 0 || math.Abs(*action.DY) > MaxScrollDelta {
			return Action{}, errors.New("scroll requires a non-zero bounded dy")
		}
	case "done":
		if action.URL != "" || action.Selector != "" || action.Reason != "" || len(action.Result) == 0 || !json.Valid(action.Result) {
			return Action{}, errors.New("done requires a JSON result only")
		}
	case "stuck":
		if action.URL != "" || action.Selector != "" || len(action.Result) != 0 || strings.TrimSpace(action.Reason) == "" || len(action.Reason) > 512 {
			return Action{}, errors.New("stuck requires a bounded reason only")
		}
	default:
		return Action{}, errors.New("model action is not allowed in read-only mode")
	}
	return action, nil
}

// ResultSchema compiles only an in-memory schema. External references cannot
// turn model output validation into a network request.
type ResultSchema struct{ schema *jsonschema.Schema }

func CompileResultSchema(raw []byte) (*ResultSchema, error) {
	if len(raw) == 0 || len(raw) > MaxSchemaBytes {
		return nil, errors.New("output schema is empty or too large")
	}
	var shape map[string]json.RawMessage
	if err := json.Unmarshal(raw, &shape); err != nil || shape == nil {
		return nil, errors.New("output schema must be a JSON object")
	}
	compiler := jsonschema.NewCompiler()
	compiler.LoadURL = func(string) (io.ReadCloser, error) {
		return nil, errors.New("external schema references are not allowed")
	}
	const resource = "https://citadel.invalid/cobrowse-task-result.json"
	if err := compiler.AddResource(resource, bytes.NewReader(raw)); err != nil {
		return nil, fmt.Errorf("output schema: %w", err)
	}
	schema, err := compiler.Compile(resource)
	if err != nil {
		return nil, fmt.Errorf("output schema: %w", err)
	}
	return &ResultSchema{schema: schema}, nil
}

func (s *ResultSchema) Validate(raw []byte) error {
	if s == nil || s.schema == nil {
		return errors.New("output schema is unavailable")
	}
	if len(raw) == 0 || len(raw) > MaxResultBytes {
		return errors.New("result is empty or too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var result any
	if err := dec.Decode(&result); err != nil {
		return fmt.Errorf("decode result: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("result must be one JSON value")
	}
	if err := s.schema.Validate(result); err != nil {
		return fmt.Errorf("result violates output schema: %w", err)
	}
	return nil
}
