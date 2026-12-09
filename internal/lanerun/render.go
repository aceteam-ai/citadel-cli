package lanerun

import (
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

// Runner constants. These, the transport table and the closed flag table are the
// only sources of argv; nothing from a profile, a task or a patch is.
const (
	// TraceHeaderName carries the run id on every gateway request from a
	// harness that can carry a custom header.
	TraceHeaderName = "X-Lane-Run-Id"
	// RunMarkerEnv names the run in the harness environment (diagnostic only;
	// containment does not depend on it).
	RunMarkerEnv = "CITADEL_LANE_RUN"
	// fixedPrompt is the single positional argument of every run. The task text
	// is in a file in the checkout, never in argv.
	fixedPrompt = "Read " + LaneDirName + "/OVERLAY.md and then " + LaneDirName +
		"/TASK.md, carry out the task in this checkout, and write your final report to " +
		LaneDirName + "/REPORT.md."
)

var runIDPattern = regexp.MustCompile(`^lane-[0-9a-f]{16}$`)

// approvalArgs is the closed code table of per-harness approval-mode arguments
// the runner appends (the transport table holds only the one-shot selector). A
// harness with no row cannot be run: the runner never guesses a permission
// flag. Rows are added with the live verification of the harness build that
// first marks its registry entry supported, so the table is empty until then.
var approvalArgs = map[string][]string{}

// RunDirs are the runner-owned, per-run directories a harness is pointed at.
type RunDirs struct {
	Home, Config, Tmp, Work string
}

// RenderInput is what the runner supplies; the registry supplies every name.
type RenderInput struct {
	Entry                *harnessregistry.Entry
	Binary               string // absolute, checked path of the executable
	RunID                string
	Model                string
	BaseURL              string
	HarnessKey           string // the stand-in key, never the lane credential
	Dirs                 RunDirs
	Path                 string // PATH for the child
	KeepRepoInstructions bool
}

// Rendered is a complete child invocation. Env is the entire environment.
type Rendered struct {
	Path string
	Args []string
	Env  []string
}

// CheckRenderable decides, from the entry alone, whether a run of it can be
// rendered at all. It is evaluated before any directory is created.
func CheckRenderable(e *harnessregistry.Entry) *Refusal {
	if e == nil {
		return refuse(ReasonHarnessUnknown, "no entry")
	}
	if err := e.Validate(); err != nil {
		return refuse(ReasonRegistryInvalid, "entry fails registry validation")
	}
	if e.AuthMode() == harnessregistry.AuthSeat {
		return refuse(ReasonSeatAuthUnsupported, "harness "+e.ID+" authenticates with its own seat; no credential is rendered")
	}
	if e.Gateway.Status != harnessregistry.GatewaySupported {
		return refuse(ReasonGatewayWireUnsupported, "harness "+e.ID+" is not gateway supported")
	}
	if _, ok := harnessregistry.TransportArgs(e.Headless); !ok {
		return refuse(ReasonRegistryInvalid, "unknown transport")
	}
	bindings := []harnessregistry.Binding{e.Gateway.BaseURL, e.Gateway.APIKey, e.Gateway.TraceHeader}
	for _, m := range e.Gateway.Models {
		bindings = append(bindings, m.Binding)
	}
	for _, b := range bindings {
		if b.Kind == harnessregistry.BindingTemplate {
			return refuse(ReasonTemplateUnsupported, "config templates are not rendered yet")
		}
	}
	if _, ok := approvalArgs[e.ID]; !ok {
		return refuse(ReasonApprovalUnverified, "no verified approval mode for "+e.ID)
	}
	return nil
}

// Render builds the child invocation for one run from the registry entry. Every
// environment variable name and flag comes from the entry (already validated
// against the closed allowlists) and every value from the runner. Anything the
// entry names that the runner cannot render is a refusal, not a skip.
func Render(in RenderInput) (*Rendered, *Refusal) {
	if r := CheckRenderable(in.Entry); r != nil {
		return nil, r
	}
	e := in.Entry
	if !runIDPattern.MatchString(in.RunID) {
		return nil, refuse(ReasonRenderInvalid, "run id is malformed")
	}
	if !modelPattern.MatchString(in.Model) {
		return nil, refuse(ReasonRenderInvalid, "model is malformed")
	}
	if err := checkEndpoint(in.BaseURL); err != "" {
		return nil, refuse(ReasonRenderInvalid, err)
	}
	if in.HarnessKey == "" || strings.ContainsAny(in.HarnessKey, "\x00\r\n") {
		return nil, refuse(ReasonRenderInvalid, "stand-in key is empty or malformed")
	}
	for _, d := range []string{in.Dirs.Home, in.Dirs.Config, in.Dirs.Tmp, in.Dirs.Work, in.Binary} {
		if !filepath.IsAbs(d) {
			return nil, refuse(ReasonRenderInvalid, "a run path is not absolute")
		}
	}
	prefix, _ := harnessregistry.TransportArgs(e.Headless)

	env := newEnvSet()
	env.set("HOME", in.Dirs.Home)
	env.set("PATH", in.Path)
	env.set("TMPDIR", in.Dirs.Tmp)
	env.set("LANG", "C.UTF-8")
	env.set("TERM", "dumb")
	env.set("NO_COLOR", "1")
	env.set("CI", "1")
	env.set(RunMarkerEnv, in.RunID)

	bind := func(b harnessregistry.Binding, value string) *Refusal {
		if b.Kind != harnessregistry.BindingEnv {
			return refuse(ReasonRenderInvalid, "binding is not an environment variable")
		}
		if !env.set(b.Name, value) {
			return refuse(ReasonRenderInvalid, "two bindings name the same variable")
		}
		return nil
	}
	if r := bind(e.Gateway.BaseURL, in.BaseURL); r != nil {
		return nil, r
	}
	if r := bind(e.Gateway.APIKey, in.HarnessKey); r != nil {
		return nil, r
	}
	for _, m := range e.Gateway.Models {
		if r := bind(m.Binding, in.Model); r != nil {
			return nil, r
		}
	}
	if e.Gateway.TraceHeader.Kind == harnessregistry.BindingEnv {
		if r := bind(e.Gateway.TraceHeader, TraceHeaderName+": "+in.RunID); r != nil {
			return nil, r
		}
	}
	if e.ConfigIsolation.ConfigDir.Kind != harnessregistry.SwitchEnv {
		return nil, refuse(ReasonRenderInvalid, "config dir is not relocatable by variable")
	}
	if !env.set(e.ConfigIsolation.ConfigDir.Name, in.Dirs.Config) {
		return nil, refuse(ReasonRenderInvalid, "two bindings name the same variable")
	}

	var flags []string
	apply := func(s harnessregistry.Switch) *Refusal {
		switch s.Kind {
		case harnessregistry.SwitchEnv:
			if s.Value == "" || !env.set(s.Name, s.Value) {
				return refuse(ReasonRenderInvalid, "an environment switch has no value or repeats a variable")
			}
		case harnessregistry.SwitchFlag:
			flags = append(flags, s.Name)
		case harnessregistry.NotApplicable:
		default:
			return refuse(ReasonRenderInvalid, "a required switch is not bound")
		}
		return nil
	}
	switches := []harnessregistry.Switch{e.ConfigIsolation.DisableProjectCfg, e.ConfigIsolation.DisableAutoupdate}
	if !in.KeepRepoInstructions {
		switches = append(switches, e.Instructions.Disable)
	}
	for _, s := range switches {
		if r := apply(s); r != nil {
			return nil, r
		}
	}

	if harnessregistry.PromptMustFollowPrefix(e.Headless) && (len(flags) > 0 || len(approvalArgs[e.ID]) > 0) {
		return nil, refuse(ReasonRenderInvalid, "this transport needs the prompt directly after its prefix")
	}
	args := append([]string(nil), prefix...)
	args = append(args, flags...)
	args = append(args, approvalArgs[e.ID]...)
	args = append(args, fixedPrompt)
	return &Rendered{Path: in.Binary, Args: args, Env: env.list()}, nil
}

// checkEndpoint accepts an https URL, or an http URL only on a loopback host,
// with no credentials, query or fragment. It returns a fixed refusal detail.
func checkEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "\r\n\x00 ") {
		return "gateway endpoint is malformed"
	}
	switch u.Scheme {
	case "https":
		return ""
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return ""
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return ""
		}
	}
	return "gateway endpoint must be https or loopback http"
}

type envSet struct {
	order []string
	vals  map[string]string
}

func newEnvSet() *envSet { return &envSet{vals: map[string]string{}} }

// set records name=value and reports false when the name was already set.
func (s *envSet) set(name, value string) bool {
	if _, dup := s.vals[name]; dup {
		return false
	}
	s.vals[name] = value
	s.order = append(s.order, name)
	return true
}

func (s *envSet) list() []string {
	out := make([]string, 0, len(s.order))
	for _, n := range s.order {
		out = append(out, n+"="+s.vals[n])
	}
	return out
}
