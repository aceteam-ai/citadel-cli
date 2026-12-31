// Package browsersteps owns the declarative step list of the proposed
// browser-steps job-template builtin (citadel-cli#1847): which actions exist,
// which keys each one takes, the bounds on every value, and the egress
// allowlist a run may navigate to. It is pure: it starts no browser, opens no
// connection and is not registered as a builtin yet. See
// docs/browser-steps.md for what is still missing before it can run.
package browsersteps

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
)

// Version is the step-list contract version this package decodes.
const Version = 1

// Bounds of a v1 step list. They are fixed policy, not operator settings.
const (
	MaxSteps          = 64
	MaxSelectorLen    = 1024
	MaxTextLen        = 4096
	MaxURLLen         = 2048
	MaxScreenshots    = 16
	MinStepTimeoutMS  = 100
	MaxStepTimeoutMS  = 60_000
	MaxTotalTimeoutMS = 600_000
)

// Action is one closed step kind. There is deliberately no action that runs
// page script or a shell command.
type Action string

const (
	ActionGoto       Action = "goto"
	ActionClick      Action = "click"
	ActionType       Action = "type"
	ActionSelect     Action = "select"
	ActionCheck      Action = "check"
	ActionWaitFor    Action = "wait_for"
	ActionExtract    Action = "extract"
	ActionScreenshot Action = "screenshot"
	ActionAssertText Action = "assert_text"
)

// Profile names the browser profile a run starts from.
type Profile string

const (
	// ProfileThrowaway is a fresh profile removed after the run.
	ProfileThrowaway Profile = "throwaway"
)

// stepKeys is the exact key set each action takes, besides "action" and
// "timeout_ms". A key outside it is refused rather than ignored.
var stepKeys = map[Action][]string{
	ActionGoto:       {"url"},
	ActionClick:      {"selector"},
	ActionType:       {"selector", "text"},
	ActionSelect:     {"selector", "value"},
	ActionCheck:      {"selector", "checked"},
	ActionWaitFor:    {"selector"},
	ActionExtract:    {"selector", "name"},
	ActionScreenshot: {"name"},
	ActionAssertText: {"selector", "text"},
}

// Step is one decoded step. Only the fields its action takes are set.
type Step struct {
	Action    Action
	TimeoutMS int
	Selector  string
	URL       string
	Text      string
	Value     string
	Checked   bool
	Name      string
}

// Plan is a validated v1 step list.
type Plan struct {
	Profile Profile
	Steps   []Step
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// credentialHints are selector fragments that point at a credential field.
// A type step into such a field is refused: credentials never ride in a step
// list. The runner must still refuse typing into any password input at run
// time, because a selector need not name the field it matches.
var credentialHints = []string{"password", "passwd", "otp", "one-time-code", "secret", "token", "api-key", "apikey"}

// Parse decodes a raw step list against allow. The document is an object with
// exactly "version", "profile" and "steps". The first step must be a goto,
// every goto URL must be permitted by allow, extract and screenshot names must
// be unique, and the step timeouts must sum to at most MaxTotalTimeoutMS.
func Parse(raw json.RawMessage, allow Allowlist) (*Plan, error) {
	v, err := jobs.DecodeTemplateJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("decode steps: %w", err)
	}
	doc, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("step list must be an object")
	}
	if err := exactKeys(doc, "version", "profile", "steps"); err != nil {
		return nil, err
	}
	version, err := intField(doc, "version")
	if err != nil || version != Version {
		return nil, fmt.Errorf("version must be %d", Version)
	}
	profile, err := stringField(doc, "profile", 32)
	if err != nil {
		return nil, err
	}
	if Profile(profile) != ProfileThrowaway {
		return nil, fmt.Errorf("profile %q is not supported", profile)
	}
	list, ok := doc["steps"].([]any)
	if !ok {
		return nil, errors.New("steps must be an array")
	}
	if len(list) == 0 || len(list) > MaxSteps {
		return nil, fmt.Errorf("steps must hold 1 to %d entries", MaxSteps)
	}
	plan := &Plan{Profile: ProfileThrowaway, Steps: make([]Step, 0, len(list))}
	names := map[string]struct{}{}
	total, shots := 0, 0
	for i, item := range list {
		step, err := parseStep(item, allow)
		if err != nil {
			return nil, fmt.Errorf("step %d: %w", i, err)
		}
		if i == 0 && step.Action != ActionGoto {
			return nil, errors.New("step 0: the first step must be goto")
		}
		if step.Name != "" {
			if _, dup := names[step.Name]; dup {
				return nil, fmt.Errorf("step %d: name %q is used twice", i, step.Name)
			}
			names[step.Name] = struct{}{}
		}
		if step.Action == ActionScreenshot {
			if shots++; shots > MaxScreenshots {
				return nil, fmt.Errorf("step %d: more than %d screenshots", i, MaxScreenshots)
			}
		}
		total += step.TimeoutMS
		if total > MaxTotalTimeoutMS {
			return nil, fmt.Errorf("step %d: step timeouts exceed %d ms in total", i, MaxTotalTimeoutMS)
		}
		plan.Steps = append(plan.Steps, step)
	}
	return plan, nil
}

func parseStep(item any, allow Allowlist) (Step, error) {
	m, ok := item.(map[string]any)
	if !ok {
		return Step{}, errors.New("must be an object")
	}
	name, ok := m["action"].(string)
	if !ok {
		return Step{}, errors.New("action must be a string")
	}
	action := Action(name)
	keys, known := stepKeys[action]
	if !known {
		return Step{}, fmt.Errorf("unknown action %q", name)
	}
	if err := exactKeys(m, append([]string{"action", "timeout_ms"}, keys...)...); err != nil {
		return Step{}, err
	}
	timeout, err := intField(m, "timeout_ms")
	if err != nil {
		return Step{}, err
	}
	if timeout < MinStepTimeoutMS || timeout > MaxStepTimeoutMS {
		return Step{}, fmt.Errorf("timeout_ms must be %d to %d", MinStepTimeoutMS, MaxStepTimeoutMS)
	}
	s := Step{Action: action, TimeoutMS: timeout}
	for _, key := range keys {
		switch key {
		case "url":
			if s.URL, err = stringField(m, key, MaxURLLen); err == nil && !allow.Permits(s.URL) {
				err = errors.New("url is not on the egress allowlist")
			}
		case "selector":
			s.Selector, err = stringField(m, key, MaxSelectorLen)
		case "text":
			s.Text, err = textField(m, key)
		case "value":
			s.Value, err = textField(m, key)
		case "checked":
			var ok bool
			if s.Checked, ok = m[key].(bool); !ok {
				err = errors.New("checked must be a boolean")
			}
		case "name":
			if s.Name, err = stringField(m, key, 64); err == nil && !nameRE.MatchString(s.Name) {
				err = errors.New("name must match [a-z0-9][a-z0-9_-]{0,63}")
			}
		}
		if err != nil {
			return Step{}, err
		}
	}
	if action == ActionType && namesCredential(s.Selector) {
		return Step{}, errors.New("type into a credential field is refused")
	}
	return s, nil
}

func namesCredential(selector string) bool {
	lower := strings.ToLower(selector)
	for _, hint := range credentialHints {
		if strings.Contains(lower, hint) {
			return true
		}
	}
	return false
}

func exactKeys(m map[string]any, allowed ...string) error {
	allow := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		allow[k] = struct{}{}
	}
	for k := range m {
		if _, ok := allow[k]; !ok {
			return fmt.Errorf("unknown key %q", k)
		}
	}
	for _, k := range allowed {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("missing key %q", k)
		}
	}
	return nil
}

func intField(m map[string]any, key string) (int, error) {
	n, ok := m[key].(json.Number)
	if !ok {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	s := n.String()
	if strings.ContainsAny(s, ".eE") || len(s) > 9 {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	v, err := n.Int64()
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", key)
	}
	return int(v), nil
}

// stringField returns a non-empty, single-line string of at most max bytes.
func stringField(m map[string]any, key string, max int) (string, error) {
	s, ok := m[key].(string)
	if !ok || s == "" {
		return "", fmt.Errorf("%s must be a non-empty string", key)
	}
	if len(s) > max {
		return "", fmt.Errorf("%s is longer than %d bytes", key, max)
	}
	if !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		return "", fmt.Errorf("%s holds a control character", key)
	}
	return s, nil
}

// textField returns non-empty typed or expected text: it may span lines but
// holds no other control character.
func textField(m map[string]any, key string) (string, error) {
	s, ok := m[key].(string)
	if !ok || s == "" {
		return "", fmt.Errorf("%s must be a non-empty string", key)
	}
	if len(s) > MaxTextLen {
		return "", fmt.Errorf("%s is longer than %d bytes", key, MaxTextLen)
	}
	if !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	}) {
		return "", fmt.Errorf("%s holds a control character", key)
	}
	return s, nil
}
