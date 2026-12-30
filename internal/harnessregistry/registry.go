// Package harnessregistry is the one source of facts about the coding harnesses
// citadel can run in a lane: which binary, which wire protocol, how to point it
// at the AceTeam gateway, how to isolate its config, and which version was last
// verified (citadel-cli#2204).
//
// The registry is data, not behavior, and it never carries a command. The
// executable prefix of a headless run comes from the code table in transport.go,
// keyed by a closed transport id. Two kinds of name in the data still reach a
// harness's argv or environment once a runner renders them: a Switch flag and an
// env variable name. Both are therefore closed too: flag names must be in
// allowedFlags (and a flag switch carries no value), and an env name must be in
// the per-harness, per-class allowlist in envallow.go, so a proxy, CA bundle,
// git, editor, shell hook, Electron or command-interpreter variable can never be
// named. Values are bounded and cannot start with a dash. Anything not yet
// verified is the literal VERIFY, never a guess; a field with nothing to turn
// off is the literal not_applicable.
//
// Decoding is strict, in the style of the harness-driver profile parsers: the
// file size is capped before decoding, unknown fields and trailing data are
// refused, every enum is closed and every string and list is bounded.
package harnessregistry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"
)

// SchemaVersion is the only registry schema version this package decodes.
const SchemaVersion = 1

// Verify is the marker for a fact that has not been verified yet.
const Verify = "VERIFY"

// Bounds on the decoded document. MaxBytes is checked before any decoding.
const (
	MaxBytes          = 256 * 1024
	MaxEntries        = 32
	maxAliases        = 8
	maxTestedVersions = 16
	maxModels         = 16
	maxReads          = 8
	maxStderrPatterns = 8
	maxExitCodes      = 8
	maxPatternLen     = 128
)

// Entry status, wire and other closed enums.
const (
	WireOpenAIChat         = "openai_chat"
	WireAnthropicMessages  = "anthropic_messages"
	WireOpenAIResponses    = "openai_responses"
	WireNone               = "none"
	AuthGateway            = "gateway"
	AuthSeat               = "seat"
	GatewaySupported       = "supported"
	GatewayUnverified      = "unverified"
	GatewayUnsupported     = "unsupported"
	InstallNPM             = "npm"
	InstallManual          = "manual"
	BindingEnv             = "env"
	BindingTemplate        = "template"
	BindingNone            = "none"
	NotApplicable          = "not_applicable"
	SwitchEnv              = "env"
	SwitchFlag             = "flag"
	SwitchNone             = "none"
	SourceObserved         = "observed"
	VerifyStatusVerified   = "verified"
	VerifyStatusNeedVerify = "verify"
)

var (
	idPattern       = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	namePattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,47}$`)
	binaryPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	envPattern      = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	flagPattern     = regexp.MustCompile(`^--?[A-Za-z][A-Za-z0-9-]{0,47}$`)
	valuePattern    = regexp.MustCompile(`^([A-Za-z0-9._][A-Za-z0-9._-]{0,31})?$`)
	slotPattern     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.]{0,47}$`)
	filePattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	packagePattern  = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]{0,63}/)?[a-z0-9][a-z0-9._-]{0,63}$`)
	versionPattern  = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)
	datePattern     = regexp.MustCompile(`^20[0-9]{2}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])$`)
	templatePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)
)

// Registry is the decoded registry document.
type Registry struct {
	SchemaVersion int     `json:"schema_version"`
	Harnesses     []Entry `json:"harnesses"`
}

// Entry is one harness.
type Entry struct {
	ID               string          `json:"id"`
	DisplayName      string          `json:"display_name"`
	Aliases          []string        `json:"aliases"`
	Binary           string          `json:"binary"`
	Install          Install         `json:"install"`
	TestedVersions   []TestedVersion `json:"tested_versions"`
	Headless         string          `json:"headless"`
	SessionTransport string          `json:"session_transport"`
	Wire             string          `json:"wire"`
	// Auth says where the harness gets its credential. Absent means gateway
	// (the AceTeam gateway through the entry's own bindings); seat means the
	// harness authenticates with its own signed-in seat and the gateway is not
	// used at all. See AuthMode and the seat rule in validate.
	Auth *string `json:"auth,omitempty"`
	// ACP says whether the harness serves the Agent Client Protocol on stdio
	// and names the fixed launch row. Absent means ACP is not declared.
	ACP             *ACP            `json:"acp,omitempty"`
	Gateway         Gateway         `json:"gateway"`
	ConfigIsolation ConfigIsolation `json:"config_isolation"`
	Instructions    Instructions    `json:"instructions"`
	MCP             MCP             `json:"mcp"`
	Permissions     Permissions     `json:"permissions"`
	Signals         Signals         `json:"signals"`
	UsageSource     string          `json:"usage_source"`
}

// ACP declares stdio Agent Client Protocol support. Launch is a closed id into
// the code table in transport.go (acpLaunchArgs); the registry never carries
// argv. Launch is present exactly when Support is yes.
type ACP struct {
	Support string `json:"support"`
	Launch  string `json:"launch,omitempty"`
}

// Install says how the binary is obtained. A pipe-to-shell installer is never
// a method.
type Install struct {
	Method  string `json:"method"`
	Package string `json:"package,omitempty"`
	Version string `json:"version,omitempty"`
}

// TestedVersion is a version whose fields were verified, with the date.
type TestedVersion struct {
	Version string `json:"version"`
	Date    string `json:"date"`
}

// Gateway says whether and how the harness can be pointed at the AceTeam
// gateway.
type Gateway struct {
	Status      string      `json:"status"`
	BaseURL     Binding     `json:"base_url"`
	APIKey      Binding     `json:"api_key"`
	Models      []ModelBind `json:"models"`
	TraceHeader Binding     `json:"trace_header"`
}

// Binding names where a value goes: an environment variable, or a slot of a
// config template the runner renders (template ids are a closed set).
type Binding struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
	Slot string `json:"slot,omitempty"`
}

// ModelBind is one variable (or template slot) through which the harness
// selects a model. Every one must be pinned for a run.
type ModelBind struct {
	Role    string  `json:"role"`
	Binding Binding `json:"binding"`
}

// Switch is an environment variable or flag that turns something off.
type Switch struct {
	Kind  string `json:"kind"`
	Name  string `json:"name,omitempty"`
	Value string `json:"value,omitempty"`
}

// ConfigIsolation says how a run keeps the harness off the user's own config.
type ConfigIsolation struct {
	ConfigDir         Switch `json:"config_dir"`
	DisableProjectCfg Switch `json:"disable_project_config"`
	DisableAutoupdate Switch `json:"disable_autoupdate"`
}

// Instructions lists the instruction files the harness loads on its own and how
// to disable that. Reads may be the single element VERIFY.
type Instructions struct {
	Reads   []string `json:"reads"`
	Disable Switch   `json:"disable"`
}

// MCP describes MCP support and the tool filter kind.
type MCP struct {
	Support     string `json:"support"`
	ConfigShape string `json:"config_shape"`
	ToolFilter  string `json:"tool_filter"`
}

// Permissions describes the harness's own permission model.
type Permissions struct {
	Prompts string `json:"prompts"`
	Policy  string `json:"policy"`
}

// Signals are how a runner recognizes throttle, auth, missing model and crash.
type Signals struct {
	Throttle     Signal `json:"throttle"`
	Auth         Signal `json:"auth"`
	ModelMissing Signal `json:"model_missing"`
	Crash        Signal `json:"crash"`
}

// Signal is a set of exit codes and bounded stderr patterns. Source is either
// observed or VERIFY; a VERIFY signal carries no codes or patterns.
type Signal struct {
	Source         string   `json:"source"`
	ExitCodes      []int    `json:"exit_codes,omitempty"`
	StderrPatterns []string `json:"stderr_patterns,omitempty"`
}

// Closed enums. Each also admits the literal VERIFY where the field can be
// unverified.
var (
	wires            = set(WireOpenAIChat, WireAnthropicMessages, WireOpenAIResponses, WireNone)
	authModes        = set(AuthGateway, AuthSeat)
	acpSupport       = setV("yes", "no")
	gatewayStatuses  = set(GatewaySupported, GatewayUnverified, GatewayUnsupported)
	installMethods   = set(InstallNPM, InstallManual)
	sessionTransport = setV("acp", "claude_stream", "codex_app_server", "pi_rpc", "none")
	usageSources     = setV("json_events", "none")
	bindingKinds     = setV(BindingEnv, BindingTemplate, BindingNone, NotApplicable)
	switchKinds      = setV(SwitchEnv, SwitchFlag, SwitchNone, NotApplicable)
	modelRoles       = set("primary", "opus", "sonnet", "haiku", "fable", "small_fast", "subagent",
		"default", "workflow_subagent", "auto_mode", "bg_classifier", "delegated_check")
	// allowedFlags is the closed set of flag names a Switch may carry. A new
	// flag is a code change reviewed with the runner that renders it.
	allowedFlags  = set("--bare", "--no-context-files")
	templates     = set("opencode_provider_json", "pi_models_json")
	mcpSupport    = setV("yes", "no")
	mcpShapes     = setV("opencode_flat", "claude_mcp_config", "none")
	mcpFilters    = setV("glob", "include_list", "none")
	promptModes   = setV("yes", "no")
	policyKinds   = setV("config_block", "flag", "none")
	signalSources = set(SourceObserved, Verify)
)

func set(v ...string) map[string]bool {
	m := make(map[string]bool, len(v))
	for _, s := range v {
		m[s] = true
	}
	return m
}

func setV(v ...string) map[string]bool {
	m := set(v...)
	m[Verify] = true
	return m
}

// Parse strictly decodes and validates a registry document.
func Parse(data []byte) (*Registry, error) {
	if len(data) > MaxBytes {
		return nil, fmt.Errorf("registry is %d bytes, over the %d byte limit", len(data), MaxBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var r Registry
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("decode registry: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("decode registry: trailing data after the document")
	}
	// encoding/json matches keys case-insensitively and keeps the last of a
	// duplicated key; neither is acceptable in a registry, so check the raw
	// document against the exact tag names too.
	if err := checkExactKeys(data, reflect.TypeOf(r)); err != nil {
		return nil, err
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// checkExactKeys walks the raw JSON next to the Go type and refuses any object
// key that is not an exact (case-sensitive) json tag of the struct, and any
// key repeated within one object.
func checkExactKeys(data []byte, t reflect.Type) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	return walkKeys(dec, t, "registry")
}

func walkKeys(dec *json.Decoder, t reflect.Type, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("decode registry: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		if tok == nil {
			// null would leave an optional field looking absent.
			return fmt.Errorf("%s: null is not allowed", path)
		}
		return nil // a scalar; its type was already checked by the decoder
	}
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	switch delim {
	case '{':
		if t.Kind() != reflect.Struct {
			return fmt.Errorf("%s: unexpected object", path)
		}
		fields := map[string]reflect.Type{}
		for i := 0; i < t.NumField(); i++ {
			name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
			if name != "" && name != "-" {
				fields[name] = t.Field(i).Type
			}
		}
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return fmt.Errorf("decode registry: %w", err)
			}
			key, _ := kt.(string)
			ft, known := fields[key]
			if !known {
				return fmt.Errorf("%s: field %q is not an exact field name", path, key)
			}
			if seen[key] {
				return fmt.Errorf("%s: field %q is repeated", path, key)
			}
			seen[key] = true
			if err := walkKeys(dec, ft, path+"."+key); err != nil {
				return err
			}
		}
	case '[':
		if t.Kind() != reflect.Slice {
			return fmt.Errorf("%s: unexpected array", path)
		}
		for dec.More() {
			if err := walkKeys(dec, t.Elem(), path+"[]"); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token() // the closing delimiter
	return err
}

func (r *Registry) validate() error {
	if r.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported registry schema_version %d (want %d)", r.SchemaVersion, SchemaVersion)
	}
	if len(r.Harnesses) == 0 || len(r.Harnesses) > MaxEntries {
		return fmt.Errorf("registry must list 1 to %d harnesses, has %d", MaxEntries, len(r.Harnesses))
	}
	names := map[string]string{} // id or alias -> owning id
	for i := range r.Harnesses {
		e := &r.Harnesses[i]
		if err := e.validate(); err != nil {
			return fmt.Errorf("harness %d (%q): %w", i, e.ID, err)
		}
		for _, n := range append([]string{e.ID}, e.Aliases...) {
			if owner, dup := names[n]; dup {
				return fmt.Errorf("name %q is used by both %q and %q", n, owner, e.ID)
			}
			names[n] = e.ID
		}
	}
	return nil
}

func (e *Entry) validate() error {
	if !idPattern.MatchString(e.ID) {
		return errors.New("id is not a lowercase identifier")
	}
	if !namePattern.MatchString(e.DisplayName) {
		return errors.New("display_name is empty, too long or has unsupported characters")
	}
	// walkKeys refuses null, so a nil list here was absent. Every list is
	// required (empty is spelled []), as in the schema.
	if e.Aliases == nil {
		return errors.New("aliases is missing")
	}
	if e.TestedVersions == nil {
		return errors.New("tested_versions is missing")
	}
	if len(e.Aliases) > maxAliases {
		return errors.New("too many aliases")
	}
	for _, a := range e.Aliases {
		if !idPattern.MatchString(a) {
			return fmt.Errorf("alias %q is not a lowercase identifier", a)
		}
	}
	if !binaryPattern.MatchString(e.Binary) {
		return errors.New("binary must be a bare executable name")
	}
	if err := e.Install.validate(); err != nil {
		return fmt.Errorf("install: %w", err)
	}
	if len(e.TestedVersions) > maxTestedVersions {
		return errors.New("too many tested_versions")
	}
	seenTested := map[string]bool{}
	for _, t := range e.TestedVersions {
		if !versionPattern.MatchString(t.Version) || !datePattern.MatchString(t.Date) {
			return fmt.Errorf("tested version %q dated %q is malformed", t.Version, t.Date)
		}
		if seenTested[t.Version] {
			return fmt.Errorf("tested version %q is listed twice", t.Version)
		}
		seenTested[t.Version] = true
	}
	if _, ok := transportArgs[e.Headless]; !ok {
		return fmt.Errorf("headless transport %q is not in the transport table", e.Headless)
	}
	if !sessionTransport[e.SessionTransport] {
		return fmt.Errorf("unknown session_transport %q", e.SessionTransport)
	}
	if !wires[e.Wire] {
		return fmt.Errorf("unknown wire %q", e.Wire)
	}
	if !usageSources[e.UsageSource] {
		return fmt.Errorf("unknown usage_source %q", e.UsageSource)
	}
	if err := e.validateAuthAndACP(); err != nil {
		return err
	}
	if err := e.Gateway.validate(e.ID, e.Wire); err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	if err := e.ConfigIsolation.validate(e.ID); err != nil {
		return fmt.Errorf("config_isolation: %w", err)
	}
	if e.Gateway.Status == GatewaySupported {
		// A run needs a config dir it can relocate, a way to stop the harness
		// updating itself, and a way to keep the repository's own settings and
		// instruction files out of the run (or an explicit statement that there
		// is nothing to turn off). VERIFY and none are not facts a runner can
		// rely on.
		if e.ConfigIsolation.ConfigDir.Kind != SwitchEnv ||
			!switchBound(e.ConfigIsolation.DisableAutoupdate, false) {
			return errors.New("supported gateway must bind config_dir and disable_autoupdate")
		}
		if !switchBound(e.ConfigIsolation.DisableProjectCfg, true) {
			return errors.New("supported gateway must bind disable_project_config or mark it not_applicable")
		}
		if !switchBound(e.Instructions.Disable, true) {
			return errors.New("supported gateway must bind instructions.disable or mark it not_applicable")
		}
	}
	if err := e.Instructions.validate(e.ID); err != nil {
		return fmt.Errorf("instructions: %w", err)
	}
	if !mcpSupport[e.MCP.Support] || !mcpShapes[e.MCP.ConfigShape] || !mcpFilters[e.MCP.ToolFilter] {
		return errors.New("mcp has an unknown support, config_shape or tool_filter")
	}
	if !promptModes[e.Permissions.Prompts] || !policyKinds[e.Permissions.Policy] {
		return errors.New("permissions has an unknown prompts or policy")
	}
	for name, s := range map[string]Signal{
		"throttle": e.Signals.Throttle, "auth": e.Signals.Auth,
		"model_missing": e.Signals.ModelMissing, "crash": e.Signals.Crash,
	} {
		if err := s.validate(); err != nil {
			return fmt.Errorf("signals.%s: %w", name, err)
		}
	}
	return nil
}

// validateAuthAndACP checks the closed auth enum, the seat rule and the ACP
// declaration together with session_transport.
//
// The seat rule: an entry that authenticates with its own signed-in seat has no
// gateway at all. It must carry wire none, gateway status unsupported, no
// base_url, api_key or trace_header binding and no model binding, so there is
// nothing for a runner to render and no credential it could be handed. It also
// cannot relocate its config directory by environment variable, because the
// seat lives in that directory and a fresh one would be a signed-out harness.
// A seat entry therefore can never be gateway supported, and the stricter
// supported rule (every variable bound, config relocatable) never applies to
// it. Conversely wire none is only for a seat entry.
func (e *Entry) validateAuthAndACP() error {
	if e.Auth != nil && !authModes[*e.Auth] {
		return fmt.Errorf("unknown auth %q", *e.Auth)
	}
	seat := e.AuthMode() == AuthSeat
	if seat != (e.Wire == WireNone) {
		return errors.New("wire none is for, and only for, an entry with auth seat")
	}
	if seat {
		g := e.Gateway
		if g.Status != GatewayUnsupported {
			return errors.New("a seat entry cannot have a gateway: status must be unsupported")
		}
		if g.BaseURL.Kind != BindingNone || g.APIKey.Kind != BindingNone || g.TraceHeader.Kind != BindingNone || len(g.Models) != 0 {
			return errors.New("a seat entry binds no gateway base_url, api_key, trace_header or model")
		}
		if e.ConfigIsolation.ConfigDir.Kind == SwitchEnv {
			return errors.New("a seat entry cannot relocate its config dir: the seat lives there")
		}
	}
	if e.ACP == nil {
		if e.SessionTransport == "acp" {
			return errors.New("session_transport acp needs an acp declaration")
		}
		return nil
	}
	if !acpSupport[e.ACP.Support] {
		return fmt.Errorf("unknown acp support %q", e.ACP.Support)
	}
	if e.ACP.Support == "yes" {
		if _, ok := acpLaunchArgs[e.ACP.Launch]; !ok {
			return fmt.Errorf("acp launch %q is not in the launch table", e.ACP.Launch)
		}
		if e.SessionTransport != "acp" {
			return errors.New("acp support yes needs session_transport acp")
		}
	} else if e.ACP.Launch != "" {
		return errors.New("acp launch is only for support yes")
	}
	if e.SessionTransport == "acp" && e.ACP.Support != "yes" {
		return errors.New("session_transport acp needs acp support yes")
	}
	return nil
}

// AuthMode returns the entry's authentication mode: AuthSeat or, when the field
// is absent (every entry that predates it), AuthGateway.
func (e *Entry) AuthMode() string {
	if e.Auth == nil {
		return AuthGateway
	}
	return *e.Auth
}

// ACPLaunchArgs returns a copy of the fixed argv that starts the harness's ACP
// stdio server (after the binary), and false when the entry declares no ACP
// support. The argv comes only from the code table.
func (e *Entry) ACPLaunchArgs() ([]string, bool) {
	if e.ACP == nil || e.ACP.Support != "yes" {
		return nil, false
	}
	a, ok := acpLaunchArgs[e.ACP.Launch]
	if !ok {
		return nil, false
	}
	return append([]string(nil), a...), true
}

// switchBound reports whether s names a real switch (an env variable or a flag),
// or, when allowNA, is explicitly marked not applicable.
func switchBound(s Switch, allowNA bool) bool {
	switch s.Kind {
	case SwitchEnv, SwitchFlag:
		return true
	case NotApplicable:
		return allowNA
	}
	return false
}

func bindingBound(b Binding, allowNA bool) bool {
	switch b.Kind {
	case BindingEnv, BindingTemplate:
		return true
	case NotApplicable:
		return allowNA
	}
	return false
}

func (i Install) validate() error {
	if !installMethods[i.Method] {
		return fmt.Errorf("unknown method %q (only npm and manual exist)", i.Method)
	}
	if i.Method == InstallManual {
		if i.Package != "" || i.Version != "" {
			return errors.New("manual install carries no package or version")
		}
		return nil
	}
	if !packagePattern.MatchString(i.Package) {
		return errors.New("npm install needs a valid package name")
	}
	if !versionPattern.MatchString(i.Version) {
		return errors.New("npm install needs a pinned version")
	}
	return nil
}

func (g Gateway) validate(id, wire string) error {
	if !gatewayStatuses[g.Status] {
		return fmt.Errorf("unknown status %q", g.Status)
	}
	if g.Models == nil {
		return errors.New("models is missing")
	}
	if len(g.Models) > maxModels {
		return errors.New("too many model bindings")
	}
	if err := g.BaseURL.validate(id, classBaseURL); err != nil {
		return fmt.Errorf("base_url: %w", err)
	}
	if err := g.APIKey.validate(id, classAPIKey); err != nil {
		return fmt.Errorf("api_key: %w", err)
	}
	if err := g.TraceHeader.validate(id, classTrace); err != nil {
		return fmt.Errorf("trace_header: %w", err)
	}
	roles := map[string]bool{}
	for _, m := range g.Models {
		if !modelRoles[m.Role] {
			return fmt.Errorf("unknown model role %q", m.Role)
		}
		if roles[m.Role] {
			return fmt.Errorf("model role %q listed twice", m.Role)
		}
		roles[m.Role] = true
		if err := m.Binding.validate(id, classModel); err != nil {
			return fmt.Errorf("model %s: %w", m.Role, err)
		}
	}
	if wire == WireOpenAIResponses && g.Status == GatewaySupported {
		return errors.New("the gateway does not serve the openai_responses wire, so it cannot be supported")
	}
	if g.Status != GatewaySupported {
		return nil
	}
	// A supported entry must be fully wired: nothing the runner needs may be
	// unverified or absent.
	for name, b := range map[string]Binding{"base_url": g.BaseURL, "api_key": g.APIKey} {
		if b.Kind != BindingEnv && b.Kind != BindingTemplate {
			return fmt.Errorf("supported gateway must name %s", name)
		}
	}
	if !bindingBound(g.TraceHeader, true) {
		return errors.New("supported gateway must bind trace_header or mark it not_applicable")
	}
	if !roles["primary"] {
		return errors.New("supported gateway must bind the primary model variable")
	}
	for _, m := range g.Models {
		if m.Binding.Kind != BindingEnv && m.Binding.Kind != BindingTemplate {
			return fmt.Errorf("supported gateway model %s must be bound", m.Role)
		}
	}
	return nil
}

func (b Binding) validate(id string, class envClass) error {
	if !bindingKinds[b.Kind] {
		return fmt.Errorf("unknown binding kind %q", b.Kind)
	}
	if b.Kind == NotApplicable && class != classTrace {
		return fmt.Errorf("%s cannot be %s", class, NotApplicable)
	}
	switch b.Kind {
	case BindingEnv:
		if !envPattern.MatchString(b.Name) || b.Slot != "" {
			return errors.New("env binding needs a variable name and no slot")
		}
		if !envAllowed(id, class, b.Name) {
			return fmt.Errorf("env variable %q is not an allowed %s variable for %q", b.Name, class, id)
		}
	case BindingTemplate:
		if !templates[b.Name] || !slotPattern.MatchString(b.Slot) {
			return errors.New("template binding needs a known template id and a slot")
		}
	default:
		if b.Name != "" || b.Slot != "" {
			return errors.New("a none, not_applicable or VERIFY binding carries no name or slot")
		}
	}
	return nil
}

func (s Switch) validate(id string, class envClass) error {
	if !switchKinds[s.Kind] {
		return fmt.Errorf("unknown switch kind %q", s.Kind)
	}
	if !valuePattern.MatchString(s.Value) {
		return errors.New("switch value has unsupported characters")
	}
	if s.Kind == NotApplicable && class != classProjectConfig && class != classInstructions {
		return fmt.Errorf("%s cannot be %s", class, NotApplicable)
	}
	switch s.Kind {
	case SwitchEnv:
		if !envPattern.MatchString(s.Name) {
			return errors.New("env switch needs a variable name")
		}
		if !envAllowed(id, class, s.Name) {
			return fmt.Errorf("env variable %q is not an allowed %s variable for %q", s.Name, class, id)
		}
		// The runner supplies the config directory; data must not name one
		// (a "." or ".." value would aim a harness at the working tree, where
		// repository settings and hooks live).
		if class == classConfigDir && s.Value != "" {
			return errors.New("the config_dir switch carries no value")
		}
	case SwitchFlag:
		if !flagPattern.MatchString(s.Name) || !allowedFlags[s.Name] {
			return fmt.Errorf("flag %q is not in the allowed flag table", s.Name)
		}
		// A flag switch is valueless: a value could be rendered as the next argv
		// token, which for these harnesses is the prompt.
		if s.Value != "" {
			return errors.New("a flag switch carries no value")
		}
	default:
		if s.Name != "" || s.Value != "" {
			return errors.New("a none, not_applicable or VERIFY switch carries no name or value")
		}
	}
	return nil
}

func (c ConfigIsolation) validate(id string) error {
	for class, s := range map[envClass]Switch{
		classConfigDir: c.ConfigDir, classProjectConfig: c.DisableProjectCfg, classAutoupdate: c.DisableAutoupdate,
	} {
		if err := s.validate(id, class); err != nil {
			return fmt.Errorf("%s: %w", class, err)
		}
	}
	if c.ConfigDir.Kind == SwitchFlag {
		return errors.New("config_dir is relocated by an environment variable, not a flag")
	}
	return nil
}

func (i Instructions) validate(id string) error {
	if i.Reads == nil {
		return errors.New("reads is missing")
	}
	if len(i.Reads) > maxReads {
		return errors.New("too many instruction files")
	}
	for _, f := range i.Reads {
		if f != Verify && !filePattern.MatchString(f) {
			return fmt.Errorf("instruction file %q is not a bare file name", f)
		}
	}
	return i.Disable.validate(id, classInstructions)
}

func (s Signal) validate() error {
	if !signalSources[s.Source] {
		return fmt.Errorf("unknown source %q", s.Source)
	}
	// Presence, not length: the schema refuses either key on a VERIFY signal,
	// even as an empty list (null was already refused by walkKeys).
	if s.Source == Verify && (s.ExitCodes != nil || s.StderrPatterns != nil) {
		return errors.New("a VERIFY signal carries no exit codes or patterns")
	}
	if len(s.ExitCodes) > maxExitCodes || len(s.StderrPatterns) > maxStderrPatterns {
		return errors.New("too many exit codes or patterns")
	}
	for _, c := range s.ExitCodes {
		if c < 1 || c > 255 {
			return fmt.Errorf("exit code %d is out of range 1 to 255", c)
		}
	}
	for _, p := range s.StderrPatterns {
		if p == "" || len(p) > maxPatternLen {
			return errors.New("stderr pattern is empty or too long")
		}
		if _, err := regexp.Compile(p); err != nil {
			return fmt.Errorf("stderr pattern %q does not compile", p)
		}
	}
	if s.Source == SourceObserved && len(s.ExitCodes) == 0 && len(s.StderrPatterns) == 0 {
		return errors.New("an observed signal needs an exit code or a pattern")
	}
	return nil
}

// Lookup returns the entry whose id or alias equals name (case-insensitive).
func (r *Registry) Lookup(name string) (*Entry, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for i := range r.Harnesses {
		e := &r.Harnesses[i]
		if e.ID == name {
			return e, true
		}
		for _, a := range e.Aliases {
			if a == name {
				return e, true
			}
		}
	}
	return nil, false
}

// HasTestedVersion reports whether v is one of the entry's tested versions.
func (e *Entry) HasTestedVersion(v string) bool {
	for _, t := range e.TestedVersions {
		if t.Version == v {
			return true
		}
	}
	return false
}

// Validate re-runs the parse-time checks on one entry. A runner that is handed
// a registry value it did not decode itself calls this before rendering from it,
// so a hand-built entry cannot name a variable, flag or transport that Parse
// would have refused.
func (e *Entry) Validate() error { return e.validate() }
