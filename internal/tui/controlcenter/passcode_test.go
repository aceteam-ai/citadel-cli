package controlcenter

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/rivo/tview"
)

// newTestControlCenterWithPermissions wires a ControlCenter to an in-memory
// permissions store, mirroring newTestSettings in settings_page_test.go so
// the passcode logic can be exercised without a running tview app.
func newTestControlCenterWithPermissions() (*ControlCenter, *config.Permissions) {
	store := config.DefaultPermissions()
	cfg := Config{
		Version: "1.0.0",
		Permissions: PermissionsCallbacks{
			Load: func() *config.Permissions {
				cp := *store
				return &cp
			},
			Save: func(p *config.Permissions) error {
				*store = *p
				return nil
			},
			SavePasscode: func(hash string) (*config.Permissions, error) {
				store.PasscodeHash = hash
				copy := *store
				return &copy, nil
			},
		},
	}
	cc := New(cfg)
	return cc, store
}

func TestPasscodeUsesTargetedSave(t *testing.T) {
	current := config.DefaultPermissions()
	current.Desktop = false
	cc := New(Config{Version: "1.0.0", Permissions: PermissionsCallbacks{
		Load: func() *config.Permissions {
			stale := *current
			stale.Desktop = true
			return &stale
		},
		Save: func(*config.Permissions) error {
			t.Fatal("whole-policy save must not run for a passcode change")
			return nil
		},
		SavePasscode: func(hash string) (*config.Permissions, error) {
			current.PasscodeHash = hash
			return current, nil
		},
	}})
	if _, err := cc.setNodePasscode("123456"); err != nil {
		t.Fatal(err)
	}
	if current.Desktop || !current.VerifyPasscode("123456") {
		t.Fatal("passcode save restored a stale Desktop grant")
	}
}

func TestSetNodePasscode_PersistsHashNotPlaintext(t *testing.T) {
	cc, store := newTestControlCenterWithPermissions()

	if store.HasPasscode() {
		t.Fatalf("expected no passcode set by default, got %+v", store)
	}

	perms, err := cc.setNodePasscode("123456")
	if err != nil {
		t.Fatalf("setNodePasscode returned error: %v", err)
	}
	if !perms.HasPasscode() {
		t.Error("returned permissions should report HasPasscode true after set")
	}
	if !store.HasPasscode() {
		t.Error("persisted store should have a passcode set")
	}
	if store.PasscodeHash == "123456" {
		t.Error("plaintext passcode must never be persisted verbatim")
	}
	if !store.VerifyPasscode("123456") {
		t.Error("stored hash should verify against the passcode that was set")
	}
	if store.VerifyPasscode("000000") {
		t.Error("stored hash should not verify against a wrong passcode")
	}
}

func TestSetNodePasscode_RotateReplacesPrevious(t *testing.T) {
	cc, store := newTestControlCenterWithPermissions()

	if _, err := cc.setNodePasscode("111111"); err != nil {
		t.Fatalf("initial set failed: %v", err)
	}
	if !store.VerifyPasscode("111111") {
		t.Fatal("expected first passcode to verify before rotation")
	}

	if _, err := cc.setNodePasscode("222222"); err != nil {
		t.Fatalf("rotate failed: %v", err)
	}
	if store.VerifyPasscode("111111") {
		t.Error("old passcode should no longer verify after rotation")
	}
	if !store.VerifyPasscode("222222") {
		t.Error("new passcode should verify after rotation")
	}
}

func TestClearNodePasscode_RemovesHashAndFailsClosed(t *testing.T) {
	cc, store := newTestControlCenterWithPermissions()

	if _, err := cc.setNodePasscode("654321"); err != nil {
		t.Fatalf("initial set failed: %v", err)
	}
	if !store.HasPasscode() {
		t.Fatal("expected passcode set before clearing")
	}

	perms, err := cc.clearNodePasscode()
	if err != nil {
		t.Fatalf("clearNodePasscode returned error: %v", err)
	}
	if perms.HasPasscode() {
		t.Error("returned permissions should report HasPasscode false after clear")
	}
	if store.HasPasscode() {
		t.Error("persisted store should have no passcode after clear")
	}
	if store.VerifyPasscode("654321") {
		t.Error("cleared passcode must fail closed: old PIN must not verify")
	}
	if store.VerifyPasscode("") {
		t.Error("cleared passcode must fail closed: empty PIN must not verify")
	}
}

func TestSetNodePasscode_NotConfigured(t *testing.T) {
	cc := New(Config{Version: "1.0.0"}) // Permissions callbacks left nil

	if _, err := cc.setNodePasscode("123456"); err == nil {
		t.Error("expected an error when permissions callbacks are not configured")
	}
	if _, err := cc.clearNodePasscode(); err == nil {
		t.Error("expected an error when permissions callbacks are not configured")
	}
}

func TestSetNodePasscode_SaveErrorPropagates(t *testing.T) {
	saveErr := errors.New("disk full")
	cfg := Config{
		Version: "1.0.0",
		Permissions: PermissionsCallbacks{
			Load:         config.DefaultPermissions,
			SavePasscode: func(string) (*config.Permissions, error) { return nil, saveErr },
		},
	}
	cc := New(cfg)

	if _, err := cc.setNodePasscode("123456"); err == nil {
		t.Error("expected setNodePasscode to propagate the save error")
	}
	if _, err := cc.clearNodePasscode(); err == nil {
		t.Error("expected clearNodePasscode to propagate the save error")
	}
}

func TestValidatePasscodeInput(t *testing.T) {
	cases := []struct {
		name    string
		pin     string
		confirm string
		wantErr bool
	}{
		{"matching", "123456", "123456", false},
		{"matching with surrounding whitespace", "  123456  ", "123456", false},
		{"empty pin", "", "123456", true},
		{"whitespace-only pin", "   ", "123456", true},
		{"mismatch", "123456", "654321", true},
		{"empty confirm", "123456", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePasscodeInput(tc.pin, tc.confirm)
			if tc.wantErr && err == nil {
				t.Errorf("validatePasscodeInput(%q, %q) = nil, want error", tc.pin, tc.confirm)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("validatePasscodeInput(%q, %q) = %v, want nil", tc.pin, tc.confirm, err)
			}
		})
	}
}

func TestPasscodeClearNeedsWarning(t *testing.T) {
	cases := []struct {
		name  string
		perms *config.Permissions
		want  bool
	}{
		{"nothing sensitive enabled", &config.Permissions{}, false},
		{"console enabled", &config.Permissions{Console: true}, true},
		{"desktop enabled", &config.Permissions{Desktop: true}, true},
		{"browser enabled", &config.Permissions{Browser: true}, true},
		{"files enabled", &config.Permissions{Files: true}, true},
		{"shell enabled (citadel#763)", &config.Permissions{Shell: true}, true},
		{"non-sensitive surfaces only", &config.Permissions{Services: true, SSH: true, Provision: true}, false},
		{"mixed sensitive and non-sensitive", &config.Permissions{Console: true, Services: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := passcodeClearNeedsWarning(tc.perms); got != tc.want {
				t.Errorf("passcodeClearNeedsWarning(%+v) = %v, want %v", tc.perms, got, tc.want)
			}
		})
	}
}

func TestBuiltinServicesActionDesc(t *testing.T) {
	cases := []struct {
		name        string
		perms       *config.Permissions
		wantCount   string
		wantWarning bool
	}{
		{"all off", &config.Permissions{}, "0/5 enabled", false},
		{"non-sensitive only, no warning", &config.Permissions{Services: true, SSH: true}, "2/5 enabled", false},
		{"sensitive enabled with passcode set, no warning", &config.Permissions{Console: true, PasscodeHash: "x"}, "1/5 enabled", false},
		{"sensitive enabled without passcode, warns", &config.Permissions{Console: true}, "1/5 enabled", true},
		{"desktop enabled without passcode, warns", &config.Permissions{Desktop: true}, "1/5 enabled", true},
		{"all five on without passcode, warns", &config.Permissions{Console: true, Desktop: true, Files: true, Services: true, SSH: true}, "5/5 enabled", true},
		{"shell alone does not count toward the N/5 tally but does warn (citadel#763)", &config.Permissions{Shell: true}, "0/5 enabled", true},
		{"shell enabled with passcode set, no warning", &config.Permissions{Shell: true, PasscodeHash: "x"}, "0/5 enabled", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := builtinServicesActionDesc(tc.perms)
			if !strings.Contains(got, tc.wantCount) {
				t.Errorf("builtinServicesActionDesc(%+v) = %q, want it to contain %q", tc.perms, got, tc.wantCount)
			}
			hasWarning := strings.Contains(got, "no passcode")
			if hasWarning != tc.wantWarning {
				t.Errorf("builtinServicesActionDesc(%+v) = %q, wantWarning=%v", tc.perms, got, tc.wantWarning)
			}
		})
	}
}

func TestSaveBuiltinPermissionsRefreshesActionsSummary(t *testing.T) {
	store := config.DefaultPermissions()
	cc := New(Config{Permissions: PermissionsCallbacks{
		Load: func() *config.Permissions { return store },
		Save: func(p *config.Permissions) error {
			copy := *p
			store = &copy
			return nil
		},
	}})
	cc.actionsView = tview.NewTable()
	cc.updateActionsPanel()
	if got := cc.actionsView.GetCell(0, 2).Text; !strings.Contains(got, "2/5 enabled") {
		t.Fatalf("initial summary = %q, want 2/5 enabled", got)
	}

	next := *store
	next.Console = true
	if err := cc.saveBuiltinPermissions(&next, "Console", true); err != nil {
		t.Fatalf("saveBuiltinPermissions: %v", err)
	}
	if got := cc.actionsView.GetCell(0, 2).Text; !strings.Contains(got, "3/5 enabled") {
		t.Fatalf("refreshed summary = %q, want 3/5 enabled", got)
	}
}

// TestSaveBuiltinPermissionsPrefersSaveToggle: with SaveToggle wired, a
// toggle is saved by name and the modal's whole struct is not written.
func TestSaveBuiltinPermissionsPrefersSaveToggle(t *testing.T) {
	var toggled []string
	saved := false
	cc := New(Config{Permissions: PermissionsCallbacks{
		Load: func() *config.Permissions { return config.DefaultPermissions() },
		Save: func(p *config.Permissions) error { saved = true; return nil },
		SaveToggle: func(name string, enabled bool) error {
			toggled = append(toggled, name+"="+strconv.FormatBool(enabled))
			return nil
		},
	}})
	cc.actionsView = tview.NewTable()
	if err := cc.saveBuiltinPermissions(config.DefaultPermissions(), "Files", true); err != nil {
		t.Fatal(err)
	}
	if saved || len(toggled) != 1 || toggled[0] != "Files=true" {
		t.Fatalf("saved=%v toggled=%v", saved, toggled)
	}
}

// TestSaveBuiltinPermissionsAppliesLive (citadel-cli#1502): with Apply wired,
// a saved toggle is applied in-process and the activity log reports the
// apply result instead of a blanket "restart pending".
func TestSaveBuiltinPermissionsAppliesLive(t *testing.T) {
	var applied []string
	cc := New(Config{Permissions: PermissionsCallbacks{
		Load:       func() *config.Permissions { return config.DefaultPermissions() },
		Save:       func(p *config.Permissions) error { return nil },
		SaveToggle: func(name string, enabled bool) error { return nil },
		Apply: func(name string, enabled bool) (string, error) {
			applied = append(applied, name+"="+strconv.FormatBool(enabled))
			if name == "Desktop" {
				return "", errors.New("no display")
			}
			return "applied live", nil
		},
	}})
	cc.actionsView = tview.NewTable()
	cc.applyAsync = func(fn func()) { fn() }

	if err := cc.saveBuiltinPermissions(config.DefaultPermissions(), "Console", true); err != nil {
		t.Fatal(err)
	}
	if err := cc.saveBuiltinPermissions(config.DefaultPermissions(), "Desktop", true); err != nil {
		t.Fatal(err)
	}
	if strings.Join(applied, ",") != "Console=true,Desktop=true" {
		t.Fatalf("applied = %v", applied)
	}
	text := cc.getActivityText()
	if !strings.Contains(text, "Console enabled (applied live)") {
		t.Fatalf("activity missing live apply:\n%s", text)
	}
	if !strings.Contains(text, "Desktop enabled (saved, not applied: no display; restart Control Center to apply)") {
		t.Fatalf("activity missing failed apply:\n%s", text)
	}
	if strings.Contains(text, "restart pending") {
		t.Fatalf("activity still says restart pending:\n%s", text)
	}
}

// A failed save never reaches Apply.
func TestSaveBuiltinPermissionsSkipsApplyOnSaveError(t *testing.T) {
	called := false
	cc := New(Config{Permissions: PermissionsCallbacks{
		Load:       func() *config.Permissions { return config.DefaultPermissions() },
		Save:       func(p *config.Permissions) error { return nil },
		SaveToggle: func(name string, enabled bool) error { return errors.New("disk full") },
		Apply:      func(name string, enabled bool) (string, error) { called = true; return "applied live", nil },
	}})
	cc.actionsView = tview.NewTable()
	cc.applyAsync = func(fn func()) { fn() }
	if err := cc.saveBuiltinPermissions(config.DefaultPermissions(), "Console", true); err == nil || called {
		t.Fatalf("err=%v called=%v", err, called)
	}
}
