// Batch form fill: one COBROWSE_SESSION job fills up to MaxCobrowseFillFields
// fields in order, on one pinned page and one connection, without a round trip
// to the platform between fields. Each field reports filled, failed or skipped
// with a fixed error code; no field value ever appears in a result, an error or
// a log. Fields already filled stay filled when a later one fails.
package platform

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// BatchFillV1 is the status capability value for Fill. A platform must not send
// a fill to a session whose status lacks it.
const BatchFillV1 = "batch_fill_v1"

// Bounds on one batch.
const (
	MaxCobrowseFillFields    = 50
	MaxCobrowseFillTextRunes = 16384
)

// MaxCobrowseFillBudget caps the whole batch, whatever budget the dispatch
// asks for. A variable so tests need not wait.
var MaxCobrowseFillBudget = 120 * time.Second

// FillKind is what a field is filled as.
type FillKind string

const (
	FillText     FillKind = "text"
	FillSelect   FillKind = "select"
	FillCheckbox FillKind = "checkbox"
)

// FillField is one field of a batch. Value is the text for FillText and the
// option value (or, with ByLabel, the option label) for FillSelect.
type FillField struct {
	Kind     FillKind
	Selector string
	Value    string
	// Clear replaces the field's content (FillText only).
	Clear bool
	// ByLabel matches a select option by its exact label instead of its value.
	ByLabel bool
	// Checked is the checkbox state wanted (FillCheckbox only).
	Checked bool
}

// String and GoString keep the value out of any formatted output.
func (f FillField) String() string   { return "fill field (" + string(f.Kind) + ")" }
func (f FillField) GoString() string { return f.String() }

// FillOptions configures one batch.
type FillOptions struct {
	// Frame selects an iframe in the pinned page, as for type.
	Frame string
	// StopOnError skips every field after the first failure.
	StopOnError bool
	// Budget is the whole batch's time, including the report reserve. Zero
	// uses the single-action budget.
	Budget time.Duration
}

// Per-field statuses.
const (
	FillStatusFilled  = "filled"
	FillStatusFailed  = "failed"
	FillStatusSkipped = "skipped"
)

// FillFieldResult is one field's outcome. It never carries the value or the
// selector; the caller has both by index.
type FillFieldResult struct {
	Index     int      `json:"index"`
	Kind      FillKind `json:"kind"`
	Status    string   `json:"status"`
	ErrorCode string   `json:"error_code,omitempty"`
	Error     string   `json:"error,omitempty"`
	// MatchedTag is input, textarea, select or contenteditable, never a name
	// the page chose.
	MatchedTag string `json:"matched_tag,omitempty"`
	// Dispatched is true when input may have reached the page. A failed field
	// with it set must not be retried blindly.
	Dispatched bool `json:"dispatched,omitempty"`
	// Unconfirmed is true for a filled text field whose content did not read
	// back as exactly the value sent (an input mask or maxlength can change it).
	Unconfirmed bool `json:"unconfirmed,omitempty"`
}

// Batch outcomes.
const (
	FillOutcomeFilled  = "filled"
	FillOutcomePartial = "partial"
	FillOutcomeFailed  = "failed"
)

// FillResult is the outcome of one batch.
type FillResult struct {
	Outcome     string `json:"outcome"`
	FilledCount int    `json:"filled_count"`
	TotalCount  int    `json:"total_count"`
	TimedOut    bool   `json:"timed_out,omitempty"`
	// StoppedReason is the error code that ended the batch early, if any.
	StoppedReason string            `json:"stopped_reason,omitempty"`
	Results       []FillFieldResult `json:"results"`
	// Status is the session status read back after the batch.
	Status CobrowseSessionStatus `json:"-"`
}

// FillFieldError is a validation refusal. Reason is always a fixed string, so
// the error never carries a value. Index is -1 for the batch as a whole.
type FillFieldError struct {
	Index  int
	Reason string
}

func (e *FillFieldError) Error() string {
	if e.Index < 0 {
		return "fill: " + e.Reason
	}
	return fmt.Sprintf("fill field %d: %s", e.Index, e.Reason)
}

// ValidateFillFields refuses a batch before anything is sent.
func ValidateFillFields(fields []FillField) error {
	if len(fields) == 0 || len(fields) > MaxCobrowseFillFields {
		return &FillFieldError{Index: -1, Reason: fmt.Sprintf("a batch needs 1 to %d fields", MaxCobrowseFillFields)}
	}
	for i, f := range fields {
		bad := func(reason string) error { return &FillFieldError{Index: i, Reason: reason} }
		if strings.TrimSpace(f.Selector) == "" {
			return bad("selector is required")
		}
		if len(f.Selector) > MaxCobrowseSelectorLen {
			return bad(fmt.Sprintf("selector is longer than %d bytes", MaxCobrowseSelectorLen))
		}
		if utf8.RuneCountInString(f.Value) > MaxCobrowseFillTextRunes {
			return bad(fmt.Sprintf("value is longer than %d characters", MaxCobrowseFillTextRunes))
		}
		switch f.Kind {
		case FillText:
			if f.ByLabel || f.Checked {
				return bad("a text field takes only value and clear")
			}
			if f.Value == "" && !f.Clear {
				return bad("an empty value requires clear")
			}
		case FillSelect:
			if f.Clear || f.Checked {
				return bad("a select field takes only option or option_label")
			}
			if f.ByLabel && f.Value == "" {
				return bad("option_label must not be empty")
			}
		case FillCheckbox:
			if f.Value != "" || f.Clear || f.ByLabel {
				return bad("a checkbox field takes only checked")
			}
		default:
			return bad("unknown field kind")
		}
	}
	return nil
}

// Per-field error codes. The message for each is fixed.
var fillErrorMessages = map[string]string{
	"not_found":         "no element matches the selector",
	"not_editable":      "the selector does not match an editable field",
	"not_a_select":      "the selector does not match a select",
	"option_not_found":  "no enabled option matches",
	"not_a_checkbox":    "the selector does not match a checkbox",
	"disabled":          "the field is disabled",
	"focus_lost":        "the field did not keep focus",
	"target_changed":    "the field changed before the edit",
	"selection_changed": "the selection changed before the edit",
	"not_confirmed":     "the field did not read back as filled",
	"page_changed":      "the page changed during the fill",
	"effect_guard_gap":  "the browser effect guard cannot cover this page",
	"handed_off":        "control left the agent",
	"not_started":       "the browser session is not running",
	"native_dialog":     "a native browser dialog interrupted the fill",
	"timeout":           "the fill hit its time limit",
	"refused":           "the page refused the edit",
	"failed":            "the field could not be filled",
}

// fillPageError is a code a fill script returned; only known codes survive.
type fillPageError struct{ code string }

func (e *fillPageError) Error() string { return fillErrorMessages[e.code] }

func pageFillError(code string) error {
	switch code {
	case "not_found", "not_a_select", "option_not_found", "not_a_checkbox", "disabled", "not_confirmed":
		return &fillPageError{code: code}
	}
	return &fillPageError{code: "refused"}
}

// errFillPageChanged: the document is not the one the batch began on.
var errFillPageChanged = errors.New("the page changed during the fill")

// editRefusalCodes maps the fixed edit refusals to fill codes.
var editRefusalCodes = map[string]string{
	"no element matches the selector":               "not_found",
	"the selector does not match an editable field": "not_editable",
	"the field did not take focus":                  "focus_lost",
	"the focused element is not an editable field":  "not_editable",
	"the target is no longer an editable field":     "target_changed",
	"the field lost focus":                          "focus_lost",
	"the selection does not span the whole field":   "selection_changed",
	genericEditRefusal:                              "refused",
}

// classifyFillError maps a field's error to a fixed code and whether the batch
// must stop whatever StopOnError says (the session or page is no longer the one
// the batch was acting on, or its time is spent).
func classifyFillError(err error) (code string, fatal bool) {
	var pe *fillPageError
	switch {
	case errors.Is(err, ErrHandedOff), errors.Is(err, errDriverLostMidAction):
		return "handed_off", true
	case errors.Is(err, ErrNotStarted):
		return "not_started", true
	case errors.Is(err, ErrTargetChanged), errors.Is(err, ErrPageRefused), errors.Is(err, errFillPageChanged):
		return "page_changed", true
	case errors.Is(err, ErrEffectGuardGap):
		return "effect_guard_gap", true
	case errors.Is(err, errNativeDialog):
		return "native_dialog", true
	case isTimeoutErr(err), errors.Is(err, context.Canceled):
		return "timeout", true
	case errors.Is(err, errEditTargetMoved):
		return "target_changed", false
	case errors.Is(err, errEditSelectionChanged):
		return "selection_changed", false
	case errors.Is(err, errFieldNotEmptied):
		return "not_confirmed", false
	case errors.As(err, &pe):
		return pe.code, false
	}
	if code, ok := editRefusalCodes[err.Error()]; ok {
		return code, false
	}
	return "failed", false
}

// safeFillTag reduces a matched element to a fixed tag name.
func safeFillTag(kind FillKind, tag string) string {
	switch tag {
	case "input", "textarea", "select":
		return tag
	}
	if kind == FillText && tag != "" {
		return "contenteditable"
	}
	return ""
}

// newFillBudget is newActionBudget sized for a batch: total includes the
// report reserve, which stays for reading the page back after the last field.
func newFillBudget(total time.Duration) (actionBudget, context.CancelFunc) {
	if total <= 0 {
		total = CobrowseActionDeadline + cobrowseReportReserve
	}
	if total > MaxCobrowseFillBudget {
		total = MaxCobrowseFillBudget
	}
	act := total - cobrowseReportReserve
	if act < total/2 {
		act = total / 2
	}
	op, cancelOp := context.WithTimeout(context.Background(), total)
	actCtx, cancelAct := context.WithTimeout(op, act)
	return actionBudget{op: op, act: actCtx}, func() { cancelAct(); cancelOp() }
}

// Fill fills fields in order in one session's page. Validation and session
// refusals (unknown session, handed off, not started, a changed page before
// anything was sent) return an error and send nothing. Otherwise every field
// gets a result: a field failure is recorded and the batch continues, unless
// StopOnError is set or the failure means the batch cannot safely go on (lost
// control, a changed page, a native dialog, the budget spent), in which case
// every later field is skipped. Nothing is retried.
func (m *CobrowseSessionManager) Fill(id string, fields []FillField, o FillOptions) (FillResult, error) {
	if err := ValidateFillFields(fields); err != nil {
		return FillResult{}, err
	}
	if err := validateActionFrame(o.Frame); err != nil {
		return FillResult{}, err
	}
	s, err := m.sessionForEffectAction(id)
	if err != nil {
		return FillResult{}, err
	}
	b, cancel := newFillBudget(o.Budget)
	defer cancel()
	p, err := s.pinActionCtx(b.op)
	if err != nil {
		return FillResult{}, err
	}
	conn, err := openCDPConn(b.act, p)
	if err != nil {
		return FillResult{}, err
	}
	defer conn.Close()
	if err := pageActiveErr(b.act, p); err != nil {
		return FillResult{}, err
	}
	if err := conn.enableDialogGuard(b.act, s.viewerAttached); err != nil {
		return FillResult{}, err
	}
	run := &actionRun{s: s, p: p, ctx: b.act, conn: conn, eff: &ActionEffects{}, checkEffectGap: true}
	if o.Frame != "" {
		frame, err := prepareActionFrame(conn, o.Frame)
		if err != nil {
			return FillResult{}, err
		}
		run.frameID, run.frameContext = frame.id, frame.contextID
	}
	loader, err := run.loaderID()
	if err != nil {
		return FillResult{}, err
	}

	res := FillResult{TotalCount: len(fields), Results: make([]FillFieldResult, len(fields))}
	dispatched := false
	for i, f := range fields {
		r := &res.Results[i]
		r.Index, r.Kind = i, f.Kind
		if res.StoppedReason != "" {
			r.Status = FillStatusSkipped
			continue
		}
		eff := ActionEffects{}
		run.eff = &eff
		tag, ferr := run.fillOne(f, loader)
		r.Dispatched = eff.Dispatched
		dispatched = dispatched || eff.Dispatched
		if ferr == nil {
			r.Status, r.MatchedTag = FillStatusFilled, safeFillTag(f.Kind, tag)
			r.Unconfirmed = f.Kind == FillText && f.Clear && f.Value != "" && !eff.Cleared
			res.FilledCount++
			continue
		}
		if !dispatched && res.FilledCount == 0 && (isActionRefusal(ferr) || errors.Is(ferr, ErrEffectGuardGap)) {
			// Nothing has been sent in this batch: the refusal is the answer,
			// exactly as for a single action.
			return FillResult{}, ferr
		}
		code, fatal := classifyFillError(ferr)
		if conn.failed || b.act.Err() != nil {
			// The socket is unusable or the time is spent; nothing more can run.
			fatal = true
			if b.act.Err() != nil {
				code = "timeout"
			}
		}
		r.Status, r.ErrorCode, r.Error = FillStatusFailed, code, fillErrorMessages[code]
		if f.Kind == FillText {
			r.MatchedTag = safeFillTag(f.Kind, eff.FocusTag)
		}
		if code == "timeout" {
			res.TimedOut = true
		}
		if fatal || o.StopOnError {
			res.StoppedReason = code
		}
	}
	if res.StoppedReason == "" && conn.dialogSeen {
		res.StoppedReason = "native_dialog"
	}
	switch {
	case res.FilledCount == len(fields):
		res.Outcome = FillOutcomeFilled
	case res.FilledCount == 0 && !dispatched:
		res.Outcome = FillOutcomeFailed
	default:
		res.Outcome = FillOutcomePartial
	}
	res.Status = s.fillReadBack(b, p, conn)
	done := res.Outcome == FillOutcomeFilled
	res.Status.Done = &done
	if dispatched {
		s.markAction()
	}
	return res, nil
}

// fillReadBack reports where the page is after the batch, reading it only
// while the agent still drives the pinned page, within the report reserve.
func (s *cobrowseSession) fillReadBack(b actionBudget, p pin, conn *cdpConn) CobrowseSessionStatus {
	// Refuse to reconnect to a page after ownership or the active target moved.
	if s.fence(b.op, p) != nil {
		return s.statusWithURL(b.op)
	}
	c := conn
	if conn.failed || conn.dialogSeen || b.act.Err() != nil {
		c = nil
		if nc, err := openCDPConn(b.op, p); err == nil {
			defer nc.Close()
			if nc.enableDialogGuard(b.op, s.viewerAttached) == nil {
				c = nc
			}
		}
	}
	var ps PageState
	if c != nil && s.fence(b.op, p) == nil {
		ps, _ = readPageStateOn(c)
		// A read can race with a target change or handoff. Discard every
		// page-owned byte if the pinned page is no longer drivable.
		if s.fence(b.op, p) != nil {
			ps = PageState{}
		}
		if safe, ok := browserSigninURL(ps.URL); ok {
			ps.URL, ps.Title = safe, ""
		}
	}
	st := s.statusWithURL(b.op, ps.URL)
	st.Title = ps.Title
	// Last, so a browser sign-in page's title is blanked as for navigate.
	return withBrowserInterstitial(st)
}

// fillOne fills one field on the batch's connection. It returns the matched
// tag, before any reduction to the safe set.
func (r *actionRun) fillOne(f FillField, loader string) (string, error) {
	if err := r.s.effectGapRefusal(); err != nil {
		return "", err
	}
	// Every field must act on the document the batch began on.
	cur, err := r.loaderID()
	if err != nil {
		return "", err
	}
	if cur != loader {
		return "", errFillPageChanged
	}
	if f.Kind == FillText {
		err := r.typeEdit(f.Value, TypeOptions{Selector: f.Selector, Clear: f.Clear})
		return r.eff.FocusTag, err
	}
	var expr string
	if f.Kind == FillSelect {
		expr = fillSelectScript(f.Selector, f.Value, f.ByLabel)
	} else {
		expr = fillCheckboxScript(f.Selector, f.Checked)
	}
	if err := r.fence(); err != nil {
		return "", err
	}
	if err := r.s.effectGapRefusal(); err != nil {
		return "", err
	}
	r.s.noteEffectDispatch()
	r.eff.Dispatched = true
	var caller cdpCaller = r.conn
	if r.frameContext != 0 {
		caller = frameCaller{r.conn, r.frameContext}
	}
	val, err := evaluateOn(caller, expr, false)
	if err != nil {
		if strings.HasPrefix(err.Error(), "script error") {
			r.eff.Dispatched = false
			return "", pageFillError("")
		}
		return "", err
	}
	obj, _ := val.(map[string]any)
	if obj == nil {
		r.eff.Dispatched = false
		return "", pageFillError("")
	}
	if code, _ := obj["error"].(string); code != "" {
		touched, _ := obj["touched"].(bool)
		r.eff.Dispatched = touched
		return "", pageFillError(code)
	}
	tag, _ := obj["tag"].(string)
	return tag, nil
}

// fillSelectScript chooses one enabled option of a native select through the
// value setter and bubbling input and change events, as select does. It
// returns {ok, tag} or {error: code}; never the value or label.
func fillSelectScript(selector, want string, byLabel bool) string {
	return fmt.Sprintf(`/*fill:select*/(function(){
	var el = document.querySelector(%s);
	if (!el) return {error: "not_found"};
	if (!(el instanceof HTMLSelectElement)) return {error: "not_a_select"};
	if (el.matches(":disabled")) return {error: "disabled"};
	var want = %s, byLabel = %t;
	var option = Array.from(el.options).find(function(o){ return byLabel ? o.label === want : o.value === want; });
	if (!option || option.disabled || (option.parentElement && option.parentElement.disabled)) return {error: "option_not_found"};
	var setter = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, "value").set;
	setter.call(el, option.value);
	el.dispatchEvent(new Event("input", {bubbles: true}));
	el.dispatchEvent(new Event("change", {bubbles: true}));
	if (el.selectedOptions[0] !== option) return {error: "not_confirmed", touched: true};
	return {ok: true, tag: "select"};
})()`, jsStringLiteral(selector), jsStringLiteral(want), byLabel)
}

// fillCheckboxScript sets a checkbox to the wanted state with a click (so the
// page sees click, input and change) only when it differs, then confirms it.
func fillCheckboxScript(selector string, checked bool) string {
	return fmt.Sprintf(`/*fill:checkbox*/(function(){
	var el = document.querySelector(%s);
	if (!el) return {error: "not_found"};
	if (!(el instanceof HTMLInputElement) || String(el.type).toLowerCase() !== "checkbox") return {error: "not_a_checkbox"};
	if (el.matches(":disabled")) return {error: "disabled"};
	var want = %t;
	if (el.checked !== want) el.click();
	if (el.checked !== want) return {error: "not_confirmed", touched: true};
	return {ok: true, tag: "input"};
})()`, jsStringLiteral(selector), checked)
}
