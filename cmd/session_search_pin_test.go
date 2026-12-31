package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
)

const sessionSearchPinFixture = "org_id: org\nowner_user_id: 123e4567-e89b-42d3-a456-426614174000\n"

// The owner pin is trusted only from a regular config.yaml that no other local
// account can write: a group- or other-writable file or a symlink is refused.
func TestSessionSearchPinRefusesUntrustedConfigFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes and symlinks")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(sessionSearchPinFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if pin, err := loadSessionSearchOwnerPin(dir, "org"); err != nil || pin == "" {
		t.Fatalf("owner-only file: pin = %q, %v", pin, err)
	}
	// A world-readable file is fine: the pin is not secret, only its writer matters.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if pin, err := loadSessionSearchOwnerPin(dir, "org"); err != nil || pin == "" {
		t.Fatalf("0644 file: pin = %q, %v", pin, err)
	}
	for _, mode := range []os.FileMode{0o620, 0o602, 0o666} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if pin, err := loadSessionSearchOwnerPin(dir, "org"); err == nil || pin != "" {
			t.Fatalf("mode %o accepted: pin = %q", mode, pin)
		}
	}

	target := filepath.Join(t.TempDir(), "elsewhere.yaml")
	if err := os.WriteFile(target, []byte(sessionSearchPinFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	linkDir := t.TempDir()
	if err := os.Symlink(target, filepath.Join(linkDir, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if pin, err := loadSessionSearchOwnerPin(linkDir, "org"); err == nil || pin != "" {
		t.Fatalf("symlinked config accepted: pin = %q", pin)
	}

	bigDir := t.TempDir()
	big := sessionSearchPinFixture + "# " + strings.Repeat("x", sessionSearchPinMaxBytes) + "\n"
	if err := os.WriteFile(filepath.Join(bigDir, "config.yaml"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if pin, err := loadSessionSearchOwnerPin(bigDir, "org"); err == nil || pin != "" {
		t.Fatalf("oversized config accepted: pin = %q", pin)
	}
}

// applySessionSearchPlacement owns location coverage: a failed placement read,
// a truncated one, or a missing source that ties a pane to its session marks
// location unavailable; an unrelated missing source does not.
func TestSessionSearchPlacementCoverage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		placement    laneinventory.Report
		err          error
		wantLocation bool
	}{
		{"complete", laneinventory.Report{}, nil, false},
		{"read failed", laneinventory.Report{}, errors.New("tmux gone"), true},
		{"truncated", laneinventory.Report{Truncated: true}, nil, true},
		{"process table missing", laneinventory.Report{Unavailable: []string{"processes"}}, nil, true},
		{"pane process missing", laneinventory.Report{Unavailable: []string{"pane_process"}}, nil, true},
		{"argv missing", laneinventory.Report{Unavailable: []string{"argv"}}, nil, true},
		{"thread fds missing", laneinventory.Report{Unavailable: []string{"thread_fds"}}, nil, true},
		{"terminal scope missing", laneinventory.Report{Unavailable: []string{"terminal_scope"}}, nil, true},
		{"unrelated source missing", laneinventory.Report{Unavailable: []string{"transcript"}}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := sessionsearch.Report{Hits: []sessionsearch.Hit{{ID: "00000000-0000-0000-0000-000000000001", Harness: "claude"}}}
			applySessionSearchPlacement(&report, tc.placement, tc.err)
			if got := slices.Contains(report.Unavailable, "location"); got != tc.wantLocation {
				t.Fatalf("location unavailable = %v, want %v (%v)", got, tc.wantLocation, report.Unavailable)
			}
			if len(report.Hits) != 1 {
				t.Fatalf("placement dropped a hit: %+v", report.Hits)
			}
		})
	}
}
