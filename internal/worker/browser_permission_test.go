package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
)

func TestBrowserPermissionIndependentOfDesktop(t *testing.T) {
	for _, tc := range []struct {
		name, policy     string
		browser, desktop bool
	}{
		{"legacy disabled", "desktop: false\n", false, false},
		{"legacy enabled", "desktop: true\n", true, true},
		{"browser only", "browser: true\ndesktop: false\n", true, false},
		{"desktop only", "browser: false\ndesktop: true\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "permissions.yaml"), []byte(tc.policy), 0600); err != nil {
				t.Fatal(err)
			}
			load := func() *config.Permissions { return config.LoadPermissions(dir) }
			opts := LegacyHandlerOpts{BrowserEnabled: func() bool { return load().Browser }, DesktopEnabled: func() bool { return load().Desktop }, DesktopPasscodeState: passcodeState(true)}
			for _, kind := range []string{JobTypeCobrowse, JobTypeCobrowseSession} {
				target := &recordingDesktopHandler{}
				adapter := newBrowserLegacyHandlerAdapter(kind, target, opts)
				if adapter.CanHandle(kind) != tc.browser {
					t.Fatalf("%s advertisement", kind)
				}
				_, err := adapter.Execute(context.Background(), &Job{Type: kind, Payload: map[string]any{"passcode": testNodePasscode}}, nil)
				if tc.browser {
					if err != nil || len(target.calls()) != 1 {
						t.Fatalf("%s not executed: %v", kind, err)
					}
				} else {
					var refusal *jobs.ShellRefusal
					if !errors.As(err, &refusal) || refusal.Reason != "browser_disabled" || !strings.Contains(refusal.Message, "citadel permission browser on") || len(target.calls()) != 0 {
						t.Fatalf("%s refusal = %v", kind, err)
					}
				}
			}
			runner := NewRunner(NewMockJobSource("test", nil), CreateLegacyHandlersWithOpts(opts), RunnerConfig{})
			if runner.CanHandle(JobTypeVNCScreenshot) != tc.desktop || runner.CanHandle(JobTypeCobrowseTask) != tc.browser {
				t.Fatal("real-screen/task advertisement ignored independent permissions")
			}
			if !tc.desktop {
				target := &recordingDesktopHandler{}
				adapter := newDesktopLegacyHandlerAdapter(JobTypeVNCScreenshot, target, opts.DesktopEnabled, passcodeGate(true))
				_, err := adapter.Execute(context.Background(), &Job{Type: JobTypeVNCScreenshot, Payload: map[string]any{"passcode": testNodePasscode}}, nil)
				var refusal *jobs.ShellRefusal
				if !errors.As(err, &refusal) || refusal.Reason != "desktop_disabled" || len(target.calls()) != 0 {
					t.Fatalf("screen refusal: %v", err)
				}
			}
		})
	}
}
