//go:build linux || darwin

package cmd

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
)

func TestTranscriptSummaryReadsOnlyTheNamedSession(t *testing.T) {
	const secret = "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGH"
	home := showHome(t, "tail "+secret)
	open := func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		file, err := sessiontranscript.OpenSession(home, os.Getuid(), harness, id)
		if err != nil {
			return nil, nil, err
		}
		reader, err := sessiontranscript.NewReader(harness, id, file)
		return reader, file.Close, err
	}
	got, err := transcriptSummary(open)(context.Background(), "claude", showClaudeID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Turns != 60 || !got.TurnsExact || got.AdapterVersion != "claude/1" || got.Bytes <= 0 || got.LastTurnAt == "" {
		t.Fatalf("summary %+v", got)
	}
	if !strings.HasPrefix(got.Digest, "claude-turn-59") || strings.Contains(got.Digest, secret) || len([]rune(got.Digest)) > 280 {
		t.Fatalf("digest %q", got.Digest)
	}
	if _, err := transcriptSummary(open)(context.Background(), "claude", "99999999-2222-4333-8444-555555555555"); err == nil {
		t.Fatal("a missing session produced a summary")
	}
}
