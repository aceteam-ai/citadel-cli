package appexplore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeButton is one element of a fake screen.
type fakeButton struct {
	role   string
	id     string
	label  string
	to     string // screen it opens; "" stays
	secure bool
	effect string // "crash", "logout"
}

type fakeScreen struct {
	buttons []fakeButton
	filler  int
	// text is content that changes on every snapshot (times, bodies).
	text bool
	// alert opens on the first visit.
	alert *Alert
	// modal screens ignore Back.
	modal bool
}

// fakeApp is a navigation stack over a graph of fake screens.
type fakeApp struct {
	screens            map[string]*fakeScreen
	start              string
	stack              []string
	front              bool
	loggedIn           bool
	alert              *Alert
	visited            map[string]bool
	snapshots          int
	acted              []string // every Tap and Type, by label
	typed              map[string]string
	answers            []string
	launches           int
	positionalRefs     bool
	removeBannerOnBack bool
	backErr            error
}

func newFakeApp() *fakeApp {
	return &fakeApp{
		start: "home",
		screens: map[string]*fakeScreen{
			"home": {buttons: []fakeButton{
				{role: "Button", id: "settings", label: "Settings", to: "settings"},
				{role: "Button", id: "inbox", label: "Inbox (3)", to: "inbox"},
				{role: "Button", id: "deleteAccount", label: "Delete Account", to: "gone"},
				{role: "SearchField", id: "search", label: "Search"},
				{role: "SecureTextField", id: "pin", label: "PIN", secure: true},
			}, text: true},
			"settings": {buttons: []fakeButton{
				{role: "Cell", id: "profile", label: "Profile", to: "profile"},
				{role: "Button", id: "signout", label: "Sign Out", effect: "logout"},
				{role: "Cell", id: "about", label: "About", to: "about"},
			}},
			"inbox": {buttons: []fakeButton{
				{role: "Cell", id: "msg", label: "Message from a friend", to: "message"},
				{role: "Button", id: "compose", label: "Send Message", to: "gone"},
			}, text: true, alert: &Alert{Text: "App would like to send you notifications", Buttons: []string{"Don't Allow", "Allow"}, System: true}},
			"profile": {buttons: []fakeButton{
				{role: "Button", id: "edit", label: "Edit Name", to: "editor"},
			}},
			"editor": {buttons: []fakeButton{
				{role: "TextField", id: "name", label: "Name"},
				{role: "Button", id: "done", label: "Done", to: "profile"},
			}},
			"about":   {},
			"message": {text: true},
			"gone":    {},
		},
		front:    true,
		loggedIn: true,
		visited:  map[string]bool{},
		typed:    map[string]string{},
	}
}

func (a *fakeApp) cur() string { return a.stack[len(a.stack)-1] }

func (a *fakeApp) Launch(_ context.Context, bundle string) error {
	a.launches++
	a.stack = []string{a.start}
	a.front = true
	return nil
}

func (a *fakeApp) Frontmost(context.Context, string) (bool, error) { return a.front, nil }

func (a *fakeApp) Snapshot(context.Context) (*Node, error) {
	a.snapshots++
	name := a.cur()
	s := a.screens[name]
	root := &Node{Role: "Application", Label: "Fake", Enabled: true, Ref: "xpath:/*"}
	if a.loggedIn {
		root.Children = append(root.Children, &Node{Role: "TabBar", ID: "mainTabs", Enabled: true})
	}
	root.Children = append(root.Children, &Node{Role: "NavigationBar", ID: name, Label: name, Enabled: true})
	if s.text {
		root.Children = append(root.Children,
			&Node{Role: "StaticText", Label: fmt.Sprintf("Updated %d:%02d", a.snapshots%12, a.snapshots%60), Enabled: true},
			&Node{Role: "StaticText", Label: fmt.Sprintf("Body text variant %d", a.snapshots), Enabled: true})
	}
	for i := 0; i < s.filler; i++ {
		root.Children = append(root.Children, &Node{Role: "StaticText", Label: fmt.Sprintf("content %d", i), Enabled: true})
	}
	for i, b := range s.buttons {
		ref := fmt.Sprintf("id:%s:%d", b.id, i)
		if a.positionalRefs {
			ref = fmt.Sprintf("xpath:/*[%d]", i+1)
		}
		root.Children = append(root.Children, &Node{
			Role: b.role, ID: b.id, Label: b.label, Enabled: true, Secure: b.secure,
			Value: fmt.Sprintf("value %d", a.snapshots), Ref: ref,
		})
	}
	return root, nil
}

func (a *fakeApp) Screenshot(context.Context) ([]byte, error) {
	return []byte("png:" + a.cur()), nil
}

func (a *fakeApp) button(ref string) (fakeButton, error) {
	for i, b := range a.screens[a.cur()].buttons {
		if ref == fmt.Sprintf("id:%s:%d", b.id, i) || a.positionalRefs && ref == fmt.Sprintf("xpath:/*[%d]", i+1) {
			return b, nil
		}
	}
	return fakeButton{}, fmt.Errorf("no element %s on %s", ref, a.cur())
}

func (a *fakeApp) Tap(_ context.Context, ref string) error {
	b, err := a.button(ref)
	if err != nil {
		return err
	}
	a.acted = append(a.acted, b.label)
	switch b.effect {
	case "crash":
		a.front = false
	case "logout":
		a.loggedIn = false
	}
	if b.to != "" {
		a.stack = append(a.stack, b.to)
		a.visit(b.to)
	}
	return nil
}

func (a *fakeApp) visit(name string) {
	if s := a.screens[name]; !a.visited[name] && s.alert != nil {
		a.alert = s.alert
	}
	a.visited[name] = true
}

func (a *fakeApp) Type(_ context.Context, ref, text string) error {
	b, err := a.button(ref)
	if err != nil {
		return err
	}
	a.acted = append(a.acted, b.label)
	a.typed[b.label] = text
	return nil
}

func (a *fakeApp) Back(context.Context) error {
	if a.backErr != nil {
		return a.backErr
	}
	if len(a.stack) > 1 && !a.screens[a.cur()].modal {
		a.stack = a.stack[:len(a.stack)-1]
		if a.removeBannerOnBack && a.cur() == "home" {
			buttons := a.screens["home"].buttons
			for i, b := range buttons {
				if b.id == "dismiss" {
					a.screens["home"].buttons = append(buttons[:i], buttons[i+1:]...)
					break
				}
			}
		}
	}
	return nil
}

func (a *fakeApp) WaitIdle(context.Context) error { return nil }

func (a *fakeApp) Alert(context.Context) (*Alert, error) { return a.alert, nil }

func (a *fakeApp) AnswerAlert(_ context.Context, b string) error {
	a.answers = append(a.answers, b)
	a.alert = nil
	return nil
}

func testProfile() *Profile {
	return &Profile{
		BundleID: "com.example.fake", Platform: "ios",
		RequiresHumanLogin: true, LoginMarker: "mainTabs",
		Fixtures: map[string]string{"query": "hello"},
	}
}

func runFake(t *testing.T, app *fakeApp, p *Profile, ch Chooser, b Budgets) (*Result, mapFile, []byte) {
	t.Helper()
	dir := t.TempDir()
	res, err := Run(context.Background(), Config{Profile: p, Driver: app, Chooser: ch, Budgets: b, RunDir: dir})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	raw, err := os.ReadFile(res.MapPath)
	if err != nil {
		t.Fatal(err)
	}
	var m mapFile
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("map.json: %v", err)
	}
	return res, m, raw
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func eventsOf(m mapFile, kind string) []event {
	var out []event
	for _, e := range m.Events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func TestExploresFakeAppToFullCoverage(t *testing.T) {
	app := newFakeApp()
	res, m, _ := runFake(t, app, testProfile(), FirstUntried{}, Budgets{})
	if res.Stop != StopComplete {
		t.Fatalf("stop = %s, want complete (steps %d)", res.Stop, res.Steps)
	}
	if res.Steps > DefaultMaxSteps {
		t.Fatalf("over budget: %d steps", res.Steps)
	}
	// home, settings, profile, editor, about, inbox, message.
	if len(m.Screens) != 7 {
		t.Fatalf("screens = %d, want 7: %+v", len(m.Screens), m.Screens)
	}
	for _, s := range m.Screens {
		for _, e := range s.Elements {
			if e.Status == statusUntried {
				t.Errorf("%s/%s left untried", s.ID, e.Key)
			}
		}
		if s.Screenshot == "" {
			t.Errorf("%s has no screenshot", s.ID)
		} else if _, err := os.Stat(filepath.Join(filepath.Dir(res.MapPath), s.Screenshot)); err != nil {
			t.Errorf("screenshot missing: %v", err)
		}
	}
	for _, label := range []string{"Delete Account", "Sign Out", "PIN", "Send Message"} {
		if contains(app.acted, label) {
			t.Errorf("acted on denied element %q", label)
		}
	}
	if app.typed["Search"] != "hello" || app.typed["Name"] != "hello" {
		t.Errorf("typed = %v, want fixture values only", app.typed)
	}
	if len(app.answers) != 1 || app.answers[0] != "Don't Allow" {
		t.Errorf("permission answers = %v", app.answers)
	}
	if len(eventsOf(m, EventPermissionPrompt)) != 1 {
		t.Errorf("permission_prompt events = %+v", m.Events)
	}
	if n := len(eventsOf(m, EventBlocked)); n != 4 {
		t.Errorf("blocked events = %d, want 4: %+v", n, m.Events)
	}
	if len(m.Edges) == 0 {
		t.Fatal("no edges")
	}
	for _, label := range []string{"Settings", "Search", "Message from a friend"} {
		if !contains(app.acted, label) {
			t.Errorf("did not act on %q", label)
		}
	}
	elements := map[string]map[string]bool{}
	for _, s := range m.Screens {
		elements[s.ID] = map[string]bool{}
		for _, e := range s.Elements {
			elements[s.ID][e.Key] = true
		}
	}
	var typed bool
	for _, e := range m.Edges {
		if !elements[e.From][e.Element] {
			t.Errorf("edge has no matching element: %+v", e)
		}
		if e.Action == "type:query" && strings.HasPrefix(e.To, "s") {
			typed = true
		}
	}
	if !typed {
		t.Fatalf("missing fixture type edge in %+v", m.Edges)
	}
	for _, e := range m.Events {
		if e.Element != "" && !elements[e.Screen][e.Element] {
			t.Errorf("event has no matching element: %+v", e)
		}
	}
}

func TestMapRedactsElementData(t *testing.T) {
	const sensitive = "privatevalueax739"
	app := newFakeApp()
	app.screens["home"].buttons = append(app.screens["home"].buttons,
		fakeButton{role: "Button", id: sensitive, label: sensitive, to: "about"})
	_, m, raw := runFake(t, app, testProfile(), FirstUntried{}, Budgets{})
	for _, value := range []string{sensitive, "Message from a friend", "deleteAccount", "Don't Allow"} {
		if bytes.Contains(raw, []byte(value)) {
			t.Errorf("map contains element or alert data %q", value)
		}
	}
	for _, s := range m.Screens {
		for _, e := range s.Elements {
			if !strings.HasPrefix(e.Key, "e") {
				t.Errorf("non-opaque key: %q", e.Key)
			}
		}
	}
}

func TestTwoRunsProduceIdenticalMap(t *testing.T) {
	_, _, a := runFake(t, newFakeApp(), testProfile(), FirstUntried{}, Budgets{})
	_, _, b := runFake(t, newFakeApp(), testProfile(), FirstUntried{}, Budgets{})
	if !bytes.Equal(a, b) {
		t.Fatalf("map.json differs between runs:\n%s\n---\n%s", a, b)
	}
	// Keys are in canonical order and there is no time in the map.
	if !bytes.HasPrefix(a, []byte("{\n  \"app\"")) {
		t.Fatalf("map.json does not start with the sorted first key:\n%.80s", a)
	}
}

// insistent always names the same element.
type insistent struct {
	key   string
	calls int
	seen  []string
}

func (c *insistent) Choose(_ context.Context, req Request) (Choice, error) {
	c.calls++
	c.seen = append(c.seen, req.RejectedReason)
	return Choice{Element: c.key}, nil
}

func TestBlockedElementNeverActedOnEvenWhenChooserInsists(t *testing.T) {
	app := newFakeApp()
	ch := &insistent{key: "Button|deleteAccount|delete account"}
	res, m, _ := runFake(t, app, testProfile(), ch, Budgets{MaxChooserCalls: 20})
	if len(app.acted) != 0 {
		t.Fatalf("acted on %v", app.acted)
	}
	if res.Stop != StopChooserCalls && res.Stop != StopLoop {
		t.Fatalf("stop = %s", res.Stop)
	}
	if !contains(ch.seen, "blocked") {
		t.Fatalf("chooser was never told blocked: %v", ch.seen)
	}
	if len(eventsOf(m, EventBlocked)) == 0 {
		t.Fatal("no blocked event")
	}
}

type staleRefChooser struct {
	staleKey     string
	fixture      string
	triedStale   bool
	sawAbsent    bool
	sawRejection bool
}

func (c *staleRefChooser) Choose(_ context.Context, req Request) (Choice, error) {
	if req.RejectedReason == ReasonNotOnScreen {
		c.sawRejection = true
	}
	for _, e := range req.Untried {
		if e.Label == "Open Details" {
			return Choice{Element: e.Key}, nil
		}
	}
	if !c.triedStale {
		c.triedStale = true
		c.sawAbsent = true
		for _, e := range req.Untried {
			if e.Key == c.staleKey {
				c.sawAbsent = false
			}
		}
		return Choice{Element: c.staleKey, Fixture: c.fixture}, nil
	}
	return FirstUntried{}.Choose(context.Background(), req)
}

func TestShiftedPositionalRefNeverActsOnStaleElement(t *testing.T) {
	app := newFakeApp()
	app.positionalRefs = true
	app.removeBannerOnBack = true
	app.screens["home"] = &fakeScreen{filler: 12, buttons: []fakeButton{
		{role: "Button", id: "details", label: "Open Details", to: "details"},
		{role: "Button", id: "dismiss", label: "Dismiss"},
		{role: "Button", id: "delete", label: "Delete Account"},
	}}
	app.screens["details"] = &fakeScreen{}
	chooser := &staleRefChooser{staleKey: "Button|dismiss|dismiss"}
	res, m, _ := runFake(t, app, testProfile(), chooser, Budgets{MaxSteps: 8})
	if res.Stop != StopComplete {
		t.Fatalf("stop = %s", res.Stop)
	}
	if !chooser.triedStale || !chooser.sawAbsent || !chooser.sawRejection {
		t.Fatalf("stale choice not refused: %+v", chooser)
	}
	if contains(app.acted, "Delete Account") || contains(app.acted, "Dismiss") {
		t.Fatalf("unsafe positional action: %v", app.acted)
	}
	if len(app.acted) != 1 || app.acted[0] != "Open Details" {
		t.Fatalf("actions = %v", app.acted)
	}
	var rejected bool
	for _, e := range eventsOf(m, EventBlocked) {
		if e.Detail == ReasonNotOnScreen {
			rejected = true
		}
	}
	if !rejected {
		t.Fatalf("missing not_on_screen event: %+v", m.Events)
	}
}

func TestShiftedPositionalRefNeverTypesSecureField(t *testing.T) {
	app := newFakeApp()
	app.positionalRefs = true
	app.removeBannerOnBack = true
	app.screens["home"] = &fakeScreen{filler: 12, buttons: []fakeButton{
		{role: "Button", id: "details", label: "Open Details", to: "details"},
		{role: "TextField", id: "dismiss", label: "Dismiss"},
		{role: "SecureTextField", id: "pin", label: "PIN", secure: true},
	}}
	app.screens["details"] = &fakeScreen{}
	chooser := &staleRefChooser{staleKey: "TextField|dismiss|dismiss", fixture: "query"}
	res, _, _ := runFake(t, app, testProfile(), chooser, Budgets{MaxSteps: 8})
	if res.Stop != StopComplete || !chooser.sawAbsent || !chooser.sawRejection {
		t.Fatalf("stale type not refused: stop %s chooser %+v", res.Stop, chooser)
	}
	if len(app.typed) != 0 || contains(app.acted, "PIN") {
		t.Fatalf("typed through stale ref: actions %v typed %v", app.acted, app.typed)
	}
}

// typer asks to type literal text that is not a fixture key.
type typer struct{}

func (typer) Choose(_ context.Context, req Request) (Choice, error) {
	for _, e := range req.Untried {
		if e.TextEntry {
			return Choice{Element: e.Key, Fixture: "free text"}, nil
		}
	}
	return Choice{Element: req.Untried[0].Key}, nil
}

func TestTypeTakesOnlyFixtureKeys(t *testing.T) {
	app := newFakeApp()
	runFake(t, app, testProfile(), typer{}, Budgets{MaxSteps: 40})
	if len(app.typed) != 0 {
		t.Fatalf("typed %v", app.typed)
	}
}

func TestPermissionAllowList(t *testing.T) {
	app := newFakeApp()
	p := testProfile()
	p.PermissionPrompts.Allow = []string{"Notifications"}
	runFake(t, app, p, FirstUntried{}, Budgets{})
	if len(app.answers) != 1 || app.answers[0] != "Allow" {
		t.Fatalf("answers = %v", app.answers)
	}
}

func TestAppAlertCannotUsePermissionAllowList(t *testing.T) {
	app := newFakeApp()
	app.screens["inbox"].alert.System = false
	p := testProfile()
	p.PermissionPrompts.Allow = []string{"Notifications"}
	_, m, _ := runFake(t, app, p, FirstUntried{}, Budgets{})
	if len(app.answers) != 1 || app.answers[0] != "Don't Allow" {
		t.Fatalf("answers = %v", app.answers)
	}
	if len(eventsOf(m, EventPermissionPrompt)) != 0 {
		t.Fatalf("app alert recorded as permission prompt: %+v", m.Events)
	}
}

func TestLoginLostStopsTheRun(t *testing.T) {
	app := newFakeApp()
	p := testProfile()
	p.AllowOverride = []string{"sign out"}
	// Make Sign Out the first thing tried on settings.
	s := app.screens["settings"]
	s.buttons[0], s.buttons[1] = s.buttons[1], s.buttons[0]
	res, m, _ := runFake(t, app, p, FirstUntried{}, Budgets{})
	if res.Stop != StopLoginLost {
		t.Fatalf("stop = %s", res.Stop)
	}
	if len(eventsOf(m, EventLoginLost)) != 1 {
		t.Fatalf("events = %+v", m.Events)
	}
	if app.launches != 1 {
		t.Fatalf("launches = %d, want no relaunch after login lost", app.launches)
	}
}

func TestLoginMarkerAbsentAtStart(t *testing.T) {
	app := newFakeApp()
	app.loggedIn = false
	res, _, _ := runFake(t, app, testProfile(), FirstUntried{}, Budgets{})
	if res.Stop != StopLoginLost || len(app.acted) != 0 {
		t.Fatalf("stop = %s acted = %v", res.Stop, app.acted)
	}
}

func TestCrashStopsTheRun(t *testing.T) {
	app := newFakeApp()
	app.screens["home"].buttons = append([]fakeButton{{role: "Button", id: "boom", label: "Open Gallery", effect: "crash"}}, app.screens["home"].buttons...)
	res, m, _ := runFake(t, app, testProfile(), FirstUntried{}, Budgets{})
	if res.Stop != StopCrash || len(eventsOf(m, EventCrash)) != 1 {
		t.Fatalf("stop = %s events = %+v", res.Stop, m.Events)
	}
	if !contains([]string{m.Edges[0].To}, "stop:crash") {
		t.Fatalf("edges = %+v", m.Edges)
	}
}

func TestDeadEndRelaunches(t *testing.T) {
	app := newFakeApp()
	app.screens["about"].modal = true
	res, m, _ := runFake(t, app, testProfile(), FirstUntried{}, Budgets{})
	if res.Stop != StopComplete {
		t.Fatalf("stop = %s", res.Stop)
	}
	if len(eventsOf(m, EventDeadEnd)) == 0 || app.launches < 2 {
		t.Fatalf("dead end not handled: launches %d events %+v", app.launches, m.Events)
	}
}

func TestBackFailureRecordsReason(t *testing.T) {
	app := newFakeApp()
	app.backErr = fmt.Errorf("back unavailable")
	_, m, _ := runFake(t, app, testProfile(), FirstUntried{}, Budgets{MaxSteps: 15})
	for _, e := range eventsOf(m, EventDeadEnd) {
		if e.Detail == "back failed" {
			return
		}
	}
	t.Fatalf("back failure not recorded: %+v", m.Events)
}

func TestMaxStepsBudget(t *testing.T) {
	res, _, _ := runFake(t, newFakeApp(), testProfile(), FirstUntried{}, Budgets{MaxSteps: 3})
	if res.Stop != StopMaxSteps || res.Steps > 3 {
		t.Fatalf("stop = %s steps = %d", res.Stop, res.Steps)
	}
}

func TestWallClockBudget(t *testing.T) {
	start := time.Unix(0, 0)
	now := start
	clock := func() time.Time { now = now.Add(time.Minute); return now }
	dir := t.TempDir()
	res, err := Run(context.Background(), Config{
		Profile: testProfile(), Driver: newFakeApp(), Chooser: FirstUntried{},
		Budgets: Budgets{WallClock: 5 * time.Minute}, RunDir: dir, Now: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != StopWallClock {
		t.Fatalf("stop = %s", res.Stop)
	}
}

// countingChooser counts calls so exhausted screens can be shown to need none.
type countingChooser struct {
	FirstUntried
	screens map[string]int
}

func (c *countingChooser) Choose(ctx context.Context, req Request) (Choice, error) {
	c.screens[req.Screen]++
	if len(req.Untried) == 0 {
		return Choice{}, fmt.Errorf("called with no untried elements on %s", req.Screen)
	}
	return c.FirstUntried.Choose(ctx, req)
}

func TestExhaustedScreensNeedNoChooserCall(t *testing.T) {
	ch := &countingChooser{screens: map[string]int{}}
	res, m, _ := runFake(t, newFakeApp(), testProfile(), ch, Budgets{})
	if res.Stop != StopComplete {
		t.Fatalf("stop = %s", res.Stop)
	}
	// about and message have no elements: never asked about.
	for _, s := range m.Screens {
		if len(s.Elements) == 0 && ch.screens[s.ID] != 0 {
			t.Errorf("chooser called for empty screen %s", s.ID)
		}
	}
}

func TestRunRequiresInputs(t *testing.T) {
	if _, err := Run(context.Background(), Config{}); err == nil {
		t.Fatal("expected error")
	}
	if _, err := Run(context.Background(), Config{Profile: testProfile(), Driver: newFakeApp(), Chooser: FirstUntried{}}); err == nil || !strings.Contains(err.Error(), "run directory") {
		t.Fatalf("err = %v", err)
	}
}
