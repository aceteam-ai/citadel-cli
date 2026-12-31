// Package sessionadopt plans moving a live tmux harness pane into a declared
// session (`citadel sessions adopt`, #1716). This slice is the dry run only:
// it reads the lane inventory and one capture of each pane's visible screen,
// and decides which panes could be cut over and why the rest cannot. It writes
// no declaration, signals no process and changes no pane.
//
// The cutover itself waits for the declared-session resume form (#1715): until
// a declaration can start a holder that resumes the pane's conversation, the
// plan reports CutoverAvailable false and names the steps only.
package sessionadopt

import (
	"context"
	"regexp"
	"sort"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
)

// Refusal codes. They are a closed set; nothing observed in a pane is echoed.
const (
	RefusalHarnessUnsupported  = "harness_unsupported"
	RefusalNoResumeReference   = "no_resume_reference"
	RefusalResumeAmbiguous     = "resume_reference_ambiguous"
	RefusalAlreadyDeclared     = "pane_in_declared_session"
	RefusalNameRequired        = "name_required"
	RefusalNameInvalid         = "name_invalid"
	RefusalNameDeclared        = "name_already_declared"
	RefusalHarnessBusy         = "harness_busy"
	RefusalPromptOpen          = "prompt_open"
	RefusalDraftPending        = "draft_pending"
	RefusalScreenUnrecognized  = "screen_unrecognized"
	RefusalScreenUnavailable   = "screen_unavailable"
	RefusalPaneNotFound        = "pane_not_found"
	RefusalDeclarationsUnknown = "declarations_unavailable"
)

// Steps are the cutover order from #1716, named for the plan only.
var Steps = []string{
	"refuse_if_busy_or_prompt_open",
	"write_declaration",
	"stop_pane_harness_and_confirm_exit",
	"start_declared_holder_with_resume",
	"leave_pane_running_citadel_attach",
}

// Candidate is one pane's plan. Ready means every check this slice can make
// passed; it is not permission to cut over.
type Candidate struct {
	Target          string   `json:"target"`
	Session         string   `json:"session"`
	Window          string   `json:"window"`
	Harness         string   `json:"harness"`
	Cwd             string   `json:"cwd"`
	ResumeReference string   `json:"resume_reference,omitempty"`
	Name            string   `json:"name,omitempty"`
	Ready           bool     `json:"ready"`
	Refusals        []string `json:"refusals,omitempty"`
	Steps           []string `json:"steps,omitempty"`
}

// Plan is the dry-run result.
type Plan struct {
	DryRun           bool        `json:"dry_run"`
	CutoverAvailable bool        `json:"cutover_available"`
	Candidates       []Candidate `json:"candidates"`
	Unavailable      []string    `json:"unavailable,omitempty"`
	Truncated        bool        `json:"truncated,omitempty"`
}

// Inputs are the observations the plan is built from. Capture returns the
// plain-text visible screen of one pane id; it is called only for panes that
// passed every other check, so a refused pane is never read.
type Inputs struct {
	Report laneinventory.Report
	// Declarations is the current sessions.yaml snapshot. DeclarationsErr set
	// means it could not be read, so no name can be shown to be free.
	Declarations    declaredsession.Snapshot
	DeclarationsErr error
	Capture         func(context.Context, string) (string, error)
	// Target selects one pane id; empty plans every harness pane.
	Target string
	// Name is the declared name for the selected pane. It is ignored without
	// Target: one name cannot cover several panes.
	Name string
}

var paneID = regexp.MustCompile(`^%[0-9]{1,9}$`)

// adoptableHarnesses are the harnesses whose resume reference a declared
// holder could pass back. Other harnesses are listed and refused.
func adoptableHarness(harness string) bool { return harness == "claude" || harness == "codex" }

// ValidTarget reports whether target is a tmux pane id.
func ValidTarget(target string) bool { return paneID.MatchString(target) }

// Build makes the dry-run plan. It never fails on one pane's observation;
// each problem is a refusal on that pane.
func Build(ctx context.Context, in Inputs) Plan {
	plan := Plan{DryRun: true, Candidates: []Candidate{}, Unavailable: in.Report.Unavailable, Truncated: in.Report.Truncated}
	found := false
	for _, pane := range in.Report.Panes {
		if in.Target != "" && pane.Target != in.Target {
			continue
		}
		if in.Target == "" && pane.Harness == "other" {
			continue
		}
		found = true
		plan.Candidates = append(plan.Candidates, candidate(ctx, in, pane))
	}
	if in.Target != "" && !found {
		plan.Candidates = append(plan.Candidates, Candidate{Target: in.Target, Refusals: []string{RefusalPaneNotFound}})
	}
	sort.SliceStable(plan.Candidates, func(i, j int) bool { return plan.Candidates[i].Target < plan.Candidates[j].Target })
	return plan
}

func candidate(ctx context.Context, in Inputs, pane laneinventory.Pane) Candidate {
	c := Candidate{Target: pane.Target, Session: pane.Session, Window: pane.Window, Harness: pane.Harness, Cwd: pane.Cwd}
	refuse := func(code string) { c.Refusals = append(c.Refusals, code) }
	if pane.DeclaredSession != "" {
		refuse(RefusalAlreadyDeclared)
	}
	if !adoptableHarness(pane.Harness) {
		refuse(RefusalHarnessUnsupported)
	} else {
		switch ref, ok := resumeReference(pane); {
		case !ok:
			refuse(RefusalResumeAmbiguous)
		case ref == "":
			refuse(RefusalNoResumeReference)
		default:
			c.ResumeReference = ref
		}
	}
	if in.Target != "" {
		c.Name = in.Name
	}
	switch {
	case c.Name == "":
		refuse(RefusalNameRequired)
	case declaredsession.ValidateName(c.Name) != nil:
		refuse(RefusalNameInvalid)
		c.Name = ""
	case in.DeclarationsErr != nil:
		refuse(RefusalDeclarationsUnknown)
	default:
		if _, taken := in.Declarations.Lookup(c.Name); taken {
			refuse(RefusalNameDeclared)
		}
	}
	// The screen is read last, and only for a pane nothing else refused, so a
	// pane that cannot be adopted anyway is never captured.
	if len(c.Refusals) == 0 {
		if code := screenRefusal(ctx, in.Capture, pane.Target); code != "" {
			refuse(code)
		}
	}
	if len(c.Refusals) == 0 {
		c.Ready = true
		c.Steps = append([]string(nil), Steps...)
	}
	return c
}

// resumeReference is the single conversation the pane's harness was observed
// holding. Two different ids in one pane are ambiguous (ok false): adopting
// either could resume the wrong conversation.
func resumeReference(pane laneinventory.Pane) (string, bool) {
	seen := map[string]bool{}
	add := func(id string) {
		if norm := laneinventory.NormalizeThreadID(pane.Harness, id); norm != "" {
			seen[norm] = true
		}
	}
	add(pane.ThreadID)
	for _, id := range pane.PIDThreads {
		add(id)
	}
	if len(seen) > 1 {
		return "", false
	}
	for id := range seen {
		return id, true
	}
	return "", true
}

// screenRefusal decides from one capture whether the harness may be stopped.
// Only a recognized, idle, empty input box passes: busy output, an open choice
// prompt, typed-but-unsent text or a screen the recognizer does not know all
// refuse, because stopping the harness would lose them.
func screenRefusal(ctx context.Context, capture func(context.Context, string) (string, error), target string) string {
	if capture == nil || !ValidTarget(target) {
		return RefusalScreenUnavailable
	}
	text, err := capture(ctx, target)
	if err != nil {
		return RefusalScreenUnavailable
	}
	screen := laneop.ReadScreen(text)
	switch {
	case screen.Busy:
		return RefusalHarnessBusy
	case screen.Kind == laneop.ScreenDialog:
		return RefusalPromptOpen
	case screen.Kind != laneop.ScreenPrompt:
		return RefusalScreenUnrecognized
	case screen.Draft != "":
		return RefusalDraftPending
	}
	return ""
}
