package jobs

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/botprofile"
)

// Generic co-browse must never reach a bot profile by name (#1762).
func TestGenericCobrowseRefusesBotProfileNames(t *testing.T) {
	names := []string{"bot-ident-a", "bot-a"}
	for _, name := range names {
		_, err := runCobrowse(t, CobrowseActionStart, map[string]string{
			"profile": name,
			"url":     "https://example.test/",
		})
		if !errors.Is(err, botprofile.ErrBotProfileRestricted) {
			t.Fatalf("COBROWSE start %q: want ErrBotProfileRestricted, got %v", name, err)
		}
		if !strings.Contains(err.Error(), "bot_profile_restricted") {
			t.Fatalf("refusal does not carry the bot_profile_restricted code: %v", err)
		}
		if _, err := runSession(t, map[string]string{
			"action":  CobrowseSessionActionStart,
			"profile": name,
			"url":     "https://example.test/",
			"pin":     "synthetic-pin",
		}); !errors.Is(err, botprofile.ErrBotProfileRestricted) {
			t.Fatalf("COBROWSE_SESSION start %q: want ErrBotProfileRestricted, got %v", name, err)
		}
		if _, err := runSession(t, map[string]string{
			"action":  CobrowseSessionActionReset,
			"profile": name,
		}); !errors.Is(err, botprofile.ErrBotProfileRestricted) {
			t.Fatalf("COBROWSE_SESSION reset %q: want ErrBotProfileRestricted, got %v", name, err)
		}
	}
}

// A path into the bot-profile store is refused however it is spelled.
func TestGenericCobrowseRefusesBotProfileStorePath(t *testing.T) {
	cfg := t.TempDir()
	old := botprofile.ConfigDirs
	botprofile.ConfigDirs = func() []string { return []string{cfg} }
	t.Cleanup(func() { botprofile.ConfigDirs = old })

	for _, profile := range []string{
		botprofile.Dir(cfg),
		filepath.Join(botprofile.Dir(cfg), "bot-ident-a.enc"),
	} {
		if _, err := runCobrowse(t, CobrowseActionStart, map[string]string{
			"profile": profile,
			"url":     "https://example.test/",
		}); !errors.Is(err, botprofile.ErrBotProfileRestricted) {
			t.Fatalf("COBROWSE start %q: want ErrBotProfileRestricted, got %v", profile, err)
		}
	}
}

// The recovery start path runs the same gate before any browser is launched.
func TestCobrowseRecoveryStartRefusesBotProfile(t *testing.T) {
	h, j, f := recoveryFixture(t)
	j.Payload["profile"] = "bot-ident-a"
	if _, err := h.Execute(JobContext{}, j); !errors.Is(err, botprofile.ErrBotProfileRestricted) {
		t.Fatalf("recovery start: want ErrBotProfileRestricted, got %v", err)
	}
	if f.starts != 0 {
		t.Fatalf("refused recovery start launched %d browsers", f.starts)
	}
}

// Ordinary profiles are untouched: the gate is a refusal, not a rename.
func TestRestrictGenericCobrowseAllowsOrdinaryProfiles(t *testing.T) {
	cfg := t.TempDir()
	old := botprofile.ConfigDirs
	botprofile.ConfigDirs = func() []string { return []string{cfg} }
	t.Cleanup(func() { botprofile.ConfigDirs = old })

	for _, profile := range []string{"", "my-account", filepath.Join(cfg, "cobrowse-profile"), filepath.Join(t.TempDir(), "throwaway")} {
		if err := RestrictGenericCobrowse(profile); err != nil {
			t.Fatalf("ordinary profile %q refused: %v", profile, err)
		}
	}
}
