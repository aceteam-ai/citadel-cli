package declaredsession

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResumeTarget(t *testing.T) {
	const id = "0b9e3c1a-1111-4222-8333-444455556666"
	for _, tc := range []struct {
		harness, argv, target string
		pinned                bool
	}{
		{"claude-code", "claude", "", true},
		{"claude-code", "claude --session-id " + id, "", true},
		{"claude-code", "claude -r " + id, id, true},
		{"claude-code", "/usr/bin/claude --resume=" + id, id, true},
		{"claude-code", "claude --resume lane-title", "lane-title", true},
		{"claude-code", "claude -r", "", false},
		{"claude-code", "claude --resume --verbose", "", false},
		{"claude-code", "claude -c", "", false},
		{"claude-code", "claude --verbose --continue", "", false},
		{"claude-code", "sh -c run", "", true},
		{"codex", "codex -c model=x", "", true},
		{"codex", "codex resume " + id, id, true},
		{"codex", "codex -m x resume --yolo " + id, id, true},
		{"codex", "codex resume", "", false},
		{"codex", "codex resume --last", "", false},
		{"codex", "codex resume -m x", "", false},
		{"other", "claude -c", "", true},
	} {
		target, pinned := resumeTarget(tc.harness, strings.Fields(tc.argv))
		if target != tc.target || pinned != tc.pinned {
			t.Errorf("%s: got %q %v", tc.argv, target, pinned)
		}
	}
}

func TestTranscriptPresentReadsDeclaredHome(t *testing.T) {
	const id = "0b9e3c1a-1111-4222-8333-444455556666"
	home := t.TempDir()
	day := filepath.Join(home, ".codex", "sessions", "2026", "01", "02")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	if transcriptPresent("codex", id, []string{"HOME=" + home}) {
		t.Fatal("absent rollout reported present")
	}
	if err := os.WriteFile(filepath.Join(day, "rollout-2026-01-02T00-00-00-"+id+".jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !transcriptPresent("codex", id, []string{"HOME=" + home}) || transcriptPresent("codex", id, []string{"HOME=" + home, "CODEX_HOME=" + t.TempDir()}) {
		t.Fatal("transcript root does not follow the declared environment")
	}
}
