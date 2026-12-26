package appexplore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Driver is what the engine needs from an app driver (appdrive implements
// the device side).
type Driver interface {
	// Launch starts (or brings forward) the app.
	Launch(ctx context.Context, bundleID string) error
	// Frontmost reports whether the app is still the foreground app.
	Frontmost(ctx context.Context, bundleID string) (bool, error)
	// Snapshot returns the normalized accessibility tree of the screen.
	Snapshot(ctx context.Context) (*Node, error)
	// Screenshot returns a PNG of the screen.
	Screenshot(ctx context.Context) ([]byte, error)
	Tap(ctx context.Context, ref string) error
	Type(ctx context.Context, ref, text string) error
	Back(ctx context.Context) error
	// WaitIdle returns once the screen has settled after an action.
	WaitIdle(ctx context.Context) error
	// Alert returns the open alert, or nil when there is none.
	Alert(ctx context.Context) (*Alert, error)
	// AnswerAlert presses the button with this label.
	AnswerAlert(ctx context.Context, button string) error
}

// Alert is an open alert.
type Alert struct {
	Text    string
	Buttons []string
	// System must be set only when the driver identifies an OS permission prompt.
	System bool
}

// ElementView is what the chooser sees of an untried element.
type ElementView struct {
	Key       string `json:"key"`
	Role      string `json:"role"`
	ID        string `json:"id,omitempty"`
	Label     string `json:"label,omitempty"`
	TextEntry bool   `json:"text_entry,omitempty"`
}

// Request is one chooser call.
type Request struct {
	Screen string
	// Untried lists the screen's untried elements in document order.
	Untried []ElementView
	// Fixtures lists the profile fixture keys a type action may name.
	Fixtures []string
	// Rejected is set when the previous choice for this step was refused:
	// the element it named and why ("blocked" for a gate refusal,
	// "not_on_screen" for an element absent from the current snapshot).
	Rejected       string
	RejectedReason string
}

// Choice is the chooser's answer.
type Choice struct {
	// Element is the key of the element to act on.
	Element string
	// Fixture names the fixture to type for a text entry element.
	Fixture string
	// Leave asks the engine to leave the screen instead.
	Leave bool
}

// Chooser picks the next element to try.
type Chooser interface {
	Choose(ctx context.Context, req Request) (Choice, error)
}

// FirstUntried is the deterministic chooser: the first untried element, and
// the first fixture key for a text entry element.
type FirstUntried struct{}

// Choose implements Chooser.
func (FirstUntried) Choose(_ context.Context, req Request) (Choice, error) {
	if len(req.Untried) == 0 {
		return Choice{Leave: true}, nil
	}
	c := Choice{Element: req.Untried[0].Key}
	if req.Untried[0].TextEntry && len(req.Fixtures) > 0 {
		c.Fixture = req.Fixtures[0]
	}
	return c, nil
}

// Budgets bound a run.
type Budgets struct {
	MaxSteps        int
	MaxChooserCalls int
	WallClock       time.Duration
	// LoopWindow is how many steps without a new screen or a newly tried
	// element count as a loop.
	LoopWindow int
}

// Default budgets.
const (
	DefaultMaxSteps        = 300
	DefaultMaxChooserCalls = 600
	DefaultWallClock       = 30 * time.Minute
	DefaultLoopWindow      = 25
	// maxRejectionsPerStep bounds how often one step asks the chooser again
	// after a refusal before the step is given up.
	maxRejectionsPerStep = 3
)

func (b Budgets) withDefaults() Budgets {
	if b.MaxSteps <= 0 {
		b.MaxSteps = DefaultMaxSteps
	}
	if b.MaxChooserCalls <= 0 {
		b.MaxChooserCalls = DefaultMaxChooserCalls
	}
	if b.WallClock <= 0 {
		b.WallClock = DefaultWallClock
	}
	if b.LoopWindow <= 0 {
		b.LoopWindow = DefaultLoopWindow
	}
	return b
}

// Event kinds.
const (
	EventCrash            = "crash"
	EventDeadEnd          = "dead_end"
	EventLoop             = "loop"
	EventBlocked          = "blocked"
	EventPermissionPrompt = "permission_prompt"
	EventAlert            = "alert"
	EventLoginLost        = "login_lost"
)

// Stop reasons.
const (
	StopComplete     = "complete"
	StopMaxSteps     = "max_steps"
	StopChooserCalls = "max_chooser_calls"
	StopWallClock    = "wall_clock"
	StopCrash        = "crash"
	StopLoginLost    = "login_lost"
	StopLoop         = "loop"
)

// Config is one run.
type Config struct {
	Profile *Profile
	Driver  Driver
	Chooser Chooser
	Budgets Budgets
	// RunDir receives map.json and screens/<id>.png. It is created owner-only.
	RunDir string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Result summarizes a run.
type Result struct {
	Stop         string
	Steps        int
	ChooserCalls int
	Screens      int
	MapPath      string
}

type event struct {
	Step    int    `json:"step"`
	Kind    string `json:"kind"`
	Screen  string `json:"screen,omitempty"`
	Element string `json:"element,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

type edge struct {
	From    string `json:"from"`
	Element string `json:"element"`
	Action  string `json:"action"`
	To      string `json:"to"`
}

type run struct {
	cfg      Config
	b        Budgets
	gate     *Gate
	screens  screenSet
	edges    map[edge]bool
	events   []event
	steps    int
	calls    int
	progress int // step of the last new screen or newly tried element
	deadline time.Time
	now      func() time.Time
	// next is the screen an action just led to, already observed.
	next *screenRecord
}

// Run explores the app until it is fully covered, a budget runs out, or the
// run must stop (crash, login lost, loop). It writes map.json in every case
// except a setup error.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	if cfg.Profile == nil || cfg.Driver == nil || cfg.Chooser == nil {
		return nil, errors.New("appexplore: profile, driver and chooser are required")
	}
	if err := cfg.Profile.Validate(); err != nil {
		return nil, err
	}
	if cfg.RunDir == "" {
		return nil, errors.New("appexplore: a run directory is required")
	}
	if err := os.MkdirAll(filepath.Join(cfg.RunDir, "screens"), 0o700); err != nil {
		return nil, fmt.Errorf("appexplore: create run directory: %w", err)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	r := &run{
		cfg: cfg, b: cfg.Budgets.withDefaults(), gate: NewGate(cfg.Profile),
		edges: map[edge]bool{}, now: now,
	}
	r.deadline = now().Add(r.b.WallClock)
	stop, err := r.loop(ctx)
	if err != nil {
		return nil, err
	}
	path, err := r.writeMap(stop)
	if err != nil {
		return nil, err
	}
	return &Result{Stop: stop, Steps: r.steps, ChooserCalls: r.calls, Screens: len(r.screens.records), MapPath: path}, nil
}

func (r *run) event(kind, screen, element, detail string) {
	r.events = append(r.events, event{Step: r.steps, Kind: kind, Screen: screen, Element: element, Detail: detail})
}

func (r *run) budgetStop() string {
	switch {
	case r.steps >= r.b.MaxSteps:
		return StopMaxSteps
	case r.calls >= r.b.MaxChooserCalls:
		return StopChooserCalls
	case !r.now().Before(r.deadline):
		return StopWallClock
	}
	return ""
}

func (r *run) complete() bool {
	for _, s := range r.screens.records {
		if len(s.frontier()) > 0 {
			return false
		}
	}
	return len(r.screens.records) > 0
}

// observe answers alerts, checks the app and login, and identifies the
// current screen. stop is non-empty when the run must end.
func (r *run) observe(ctx context.Context) (rec *screenRecord, stop string, err error) {
	p := r.cfg.Profile
	d := r.cfg.Driver
	for i := 0; i < 5; i++ {
		a, err := d.Alert(ctx)
		if err != nil {
			return nil, "", fmt.Errorf("appexplore: read alert: %w", err)
		}
		if a == nil {
			break
		}
		if err := r.answerAlert(ctx, a); err != nil {
			return nil, "", err
		}
	}
	front, err := d.Frontmost(ctx, p.BundleID)
	if err != nil {
		return nil, "", fmt.Errorf("appexplore: check frontmost app: %w", err)
	}
	if !front {
		r.event(EventCrash, "", "", "app is not frontmost")
		return nil, StopCrash, nil
	}
	root, err := d.Snapshot(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("appexplore: snapshot: %w", err)
	}
	if p.LoginMarker != "" && !findMarker(root, p.LoginMarker) {
		r.event(EventLoginLost, "", "", "login marker not on screen")
		return nil, StopLoginLost, nil
	}
	s := Normalize(root)
	rec = r.screens.match(s)
	if rec == nil {
		rec = r.screens.add(s)
		r.progress = r.steps
		if err := r.screenshot(ctx, rec); err != nil {
			return nil, "", err
		}
	} else {
		rec.merge(s)
	}
	return rec, "", nil
}

func (r *run) screenshot(ctx context.Context, rec *screenRecord) error {
	png, err := r.cfg.Driver.Screenshot(ctx)
	if err != nil {
		return fmt.Errorf("appexplore: screenshot: %w", err)
	}
	rel := filepath.ToSlash(filepath.Join("screens", rec.id+".png"))
	if err := writeFileAtomic(filepath.Join(r.cfg.RunDir, rel), png); err != nil {
		return err
	}
	rec.shot = rel
	return nil
}

// answerAlert answers a permission prompt with "Don't Allow" unless the
// profile allows it, and any other alert with Cancel or its first
// non-denied button. It never presses a denied button.
func (r *run) answerAlert(ctx context.Context, a *Alert) error {
	text := strings.ToLower(a.Text)
	dont, allow := "", ""
	for _, b := range a.Buttons {
		lb := strings.ToLower(strings.TrimSpace(b))
		switch {
		case strings.HasPrefix(lb, "don") && strings.Contains(lb, "allow"):
			if dont == "" {
				dont = b
			}
		case strings.HasPrefix(lb, "allow"):
			if allow == "" {
				allow = b
			}
		}
	}
	if dont != "" {
		choice := dont
		if a.System {
			for _, s := range r.cfg.Profile.PermissionPrompts.Allow {
				if allow != "" && strings.Contains(text, strings.ToLower(s)) {
					choice = allow
					break
				}
			}
		}
		detail := "deny"
		if choice == allow {
			detail = "allow"
		}
		if a.System {
			r.event(EventPermissionPrompt, "", "", detail)
		} else {
			r.event(EventAlert, "", "", detail)
		}
		return r.press(ctx, choice)
	}
	choice := ""
	for _, b := range a.Buttons {
		if strings.EqualFold(strings.TrimSpace(b), "cancel") {
			choice = b
			break
		}
	}
	if choice == "" {
		for _, b := range a.Buttons {
			if r.gate.Check(Element{Label: b, Role: "Button"}, "") == "" {
				choice = b
				break
			}
		}
	}
	if choice == "" {
		return errors.New("appexplore: an alert offers only denied buttons")
	}
	detail := "selected"
	if strings.EqualFold(strings.TrimSpace(choice), "cancel") {
		detail = "cancel"
	}
	r.event(EventAlert, "", "", detail)
	return r.press(ctx, choice)
}

func (r *run) press(ctx context.Context, button string) error {
	if err := r.cfg.Driver.AnswerAlert(ctx, button); err != nil {
		return fmt.Errorf("appexplore: answer alert: %w", err)
	}
	return r.cfg.Driver.WaitIdle(ctx)
}

func (r *run) loop(ctx context.Context) (string, error) {
	d := r.cfg.Driver
	p := r.cfg.Profile
	if p.Start == StartLaunch {
		if err := d.Launch(ctx, p.BundleID); err != nil {
			return "", fmt.Errorf("appexplore: launch: %w", err)
		}
		if err := d.WaitIdle(ctx); err != nil {
			return "", err
		}
	}
	loops := 0
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		rec := r.next
		r.next = nil
		if rec == nil {
			var stop string
			var err error
			if rec, stop, err = r.observe(ctx); err != nil || stop != "" {
				return stop, err
			}
		}
		if r.complete() {
			return StopComplete, nil
		}
		if s := r.budgetStop(); s != "" {
			return s, nil
		}
		if r.steps-r.progress >= r.b.LoopWindow {
			r.event(EventLoop, rec.id, "", "no new screen or element")
			loops++
			if loops > 1 {
				return StopLoop, nil
			}
			r.progress = r.steps
			if err := r.relaunch(ctx); err != nil {
				return "", err
			}
			continue
		}
		if len(rec.frontier()) == 0 {
			if err := r.leave(ctx, rec); err != nil {
				return "", err
			}
			continue
		}
		stop, err := r.step(ctx, rec)
		if err != nil || stop != "" {
			return stop, err
		}
	}
}

// leave goes back from an exhausted screen with no chooser call. When back
// leaves the app on the same screen it is a dead end and the app is
// relaunched.
func (r *run) leave(ctx context.Context, rec *screenRecord) error {
	r.steps++
	if err := r.cfg.Driver.Back(ctx); err == nil {
		if err := r.cfg.Driver.WaitIdle(ctx); err != nil {
			return err
		}
		root, err := r.cfg.Driver.Snapshot(ctx)
		if err != nil {
			return fmt.Errorf("appexplore: snapshot: %w", err)
		}
		if m := r.screens.match(Normalize(root)); m != rec {
			return nil
		}
		r.event(EventDeadEnd, rec.id, "", "back does not leave the screen")
	} else {
		r.event(EventDeadEnd, rec.id, "", "back failed")
	}
	return r.relaunch(ctx)
}

// relaunch returns to the start screen. It is recovery, not a step, so a
// dead end cannot take a run past its step budget.
func (r *run) relaunch(ctx context.Context) error {
	if err := r.cfg.Driver.Launch(ctx, r.cfg.Profile.BundleID); err != nil {
		return fmt.Errorf("appexplore: relaunch: %w", err)
	}
	return r.cfg.Driver.WaitIdle(ctx)
}

// step asks the chooser for one action on rec, runs it through the gate and
// acts. The gate's refusals go back to the chooser.
func (r *run) step(ctx context.Context, rec *screenRecord) (string, error) {
	req := Request{Screen: rec.id, Fixtures: r.cfg.Profile.FixtureKeys()}
	for attempt := 0; ; attempt++ {
		if s := r.budgetStop(); s != "" {
			return s, nil
		}
		req.Untried = req.Untried[:0]
		for _, k := range rec.frontier() {
			e := rec.info[k]
			req.Untried = append(req.Untried, ElementView{Key: k, Role: e.Role, ID: e.ID, Label: e.Label, TextEntry: e.TextEntry()})
		}
		if len(req.Untried) == 0 {
			return "", nil
		}
		r.calls++
		c, err := r.cfg.Chooser.Choose(ctx, req)
		if err != nil {
			return "", fmt.Errorf("appexplore: chooser: %w", err)
		}
		if c.Leave {
			return "", r.leave(ctx, rec)
		}
		e, ok := rec.info[c.Element]
		reason := ""
		switch {
		case !ok || !rec.present[c.Element]:
			reason = ReasonNotOnScreen
		case rec.status[c.Element] != statusUntried:
			reason = ReasonAlreadyTried
			if rec.status[c.Element] == statusBlocked {
				reason = ReasonDenied
			}
		default:
			reason = r.gate.Check(e, c.Fixture)
		}
		if reason != "" {
			if ok {
				r.event(EventBlocked, rec.id, c.Element, reason)
				if rec.present[c.Element] && rec.status[c.Element] == statusUntried {
					rec.status[c.Element] = statusBlocked
					r.progress = r.steps
				}
			}
			req.Rejected, req.RejectedReason = c.Element, "blocked"
			if reason == ReasonNotOnScreen {
				req.RejectedReason = reason
			}
			if attempt+1 >= maxRejectionsPerStep {
				r.steps++
				return "", nil
			}
			continue
		}
		return r.act(ctx, rec, e, c.Fixture)
	}
}

// act runs one gated action and records the edge to the screen it led to.
func (r *run) act(ctx context.Context, rec *screenRecord, e Element, fixture string) (string, error) {
	d := r.cfg.Driver
	r.steps++
	rec.status[e.Key] = statusTried
	r.progress = r.steps
	action := "tap"
	var err error
	if e.TextEntry() {
		action = "type:" + fixture
		err = d.Type(ctx, e.Ref, r.cfg.Profile.Fixtures[fixture])
	} else {
		err = d.Tap(ctx, e.Ref)
	}
	if err != nil {
		return "", fmt.Errorf("appexplore: %s %s: %w", action, e.Key, err)
	}
	if err := d.WaitIdle(ctx); err != nil {
		return "", err
	}
	to, stop, err := r.observe(ctx)
	if err != nil {
		return "", err
	}
	if stop != "" {
		r.edges[edge{From: rec.id, Element: e.Key, Action: action, To: "stop:" + stop}] = true
		return stop, nil
	}
	r.edges[edge{From: rec.id, Element: e.Key, Action: action, To: to.id}] = true
	r.next = to
	return "", nil
}
