package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
)

func TestRunLocalSetupBrowserWelcomeGuidance(t *testing.T) {
	const hint = "If Microsoft Edge shows welcome screens, finish them, then return to the Citadel setup tab. Keep this window open."
	for _, goos := range []string{"windows", "linux", "darwin"} {
		for _, openFails := range []bool{false, true} {
			name := goos + "/opened"
			if openFails {
				name = goos + "/open-failed"
			}
			t.Run(name, func(t *testing.T) {
				home := t.TempDir()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var out bytes.Buffer
				var outputBeforeOpen string
				opens := 0
				d := localSetupDeps{
					stateDir: func() string { return home },
					env:      func() harnessEnv { return harnessEnv{goos: goos, home: home} },
					exe:      "citadel", now: time.Now,
					doctor: func(bool) []localviewer.SetupCheck { return nil },
					openURL: func(string) error {
						opens++
						outputBeforeOpen = out.String()
						cancel()
						if openFails {
							return errors.New("fake opener unavailable")
						}
						return nil
					},
				}
				if err := runLocalSetup(ctx, d, &out); err != nil {
					t.Fatal(err)
				}
				if opens != 1 {
					t.Fatalf("browser opens = %d, want 1", opens)
				}
				wantHint := goos == "windows"
				if got := strings.Contains(outputBeforeOpen, hint); got != wantHint {
					t.Errorf("guidance before browser open = %v, want %v", got, wantHint)
				}
				wantCount := 0
				if wantHint {
					wantCount = 1
				}
				if got := strings.Count(out.String(), hint); got != wantCount {
					t.Errorf("guidance count = %d, want %d", got, wantCount)
				}
				const fallback = "Could not open a browser. Open this link (it works once, for two minutes):"
				if got := strings.Contains(out.String(), fallback); got != openFails {
					t.Errorf("fallback link instruction = %v, want %v", got, openFails)
				}
				if !strings.Contains(out.String(), "Setup is open in your browser. Close this window to stop.") {
					t.Error("missing existing setup lifetime instruction")
				}
			})
		}
	}
}
