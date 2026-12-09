package sessiontranscript

import (
	"errors"
	"strings"
	"testing"
)

func TestOpencodeAllowlistAcceptsExactlyTheDatabase(t *testing.T) {
	const db = ".local/share/opencode/opencode.db"
	if !allowedRel("opencode", ocTestID, db) {
		t.Fatal("the database path was refused")
	}
	for _, rel := range []string{
		// Credentials and config beside the database.
		".local/share/opencode/auth.json",
		".local/share/opencode/mcp-auth.json",
		".config/opencode/opencode.json",
		".config/opencode/opencode.jsonc",
		".local/state/opencode/kv.json",
		// The database's own sidecars, channel databases, and other names.
		db + "-wal", db + "-shm", db + "-journal", db + ".bak", db + "/",
		".local/share/opencode/opencode-dev.db",
		".local/share/opencode/opencode-local.db",
		".local/share/opencode/storage/session/x.json",
		".local/share/opencode/log/opencode.log",
		// Shapes that reach the same file differently, or another one.
		"./" + db, ".local/share/./opencode/opencode.db", ".local/share/opencode/../opencode/opencode.db",
		"/" + db, "a/" + db, strings.ToUpper(db), ".local/share/opencode/OPENCODE.DB",
		".local\\share\\opencode\\opencode.db",
		".local/share/opencode", "opencode.db", "",
		".opencode/opencode.db", ".local/share/opencode/opencode.sqlite",
	} {
		if allowedRel("opencode", ocTestID, rel) {
			t.Fatalf("%q was allowed", rel)
		}
	}
	// The path is only for an opencode id, and only for the opencode harness.
	for _, id := range []string{"", "ses_", testID, strings.ToLower(ocTestID) + "/", "ses_ " + ocTestID[4:], ocTestID + "\n"} {
		if allowedRel("opencode", id, db) {
			t.Fatalf("id %q was allowed", id)
		}
	}
	for _, harness := range []string{"claude", "codex", "qwen", "", "OpenCode", "opencode-dev"} {
		if allowedRel(harness, ocTestID, db) || allowedRel(harness, testID, db) {
			t.Fatalf("harness %q reached the database", harness)
		}
	}
	// And no other harness's session path is accepted for opencode.
	for _, rel := range []string{
		".claude/projects/-w/" + testID + ".jsonl", ".qwen/projects/-w/chats/" + testID + ".jsonl",
		".codex/sessions/2026/12/07/rollout-2026-12-07T01-02-03-" + testID + ".jsonl",
	} {
		if allowedRel("opencode", ocTestID, rel) {
			t.Fatalf("%q was allowed for opencode", rel)
		}
	}
}

const ocTestID = "ses_0123456789abcdefABCDEFGHIJ"

func TestOpencodeIDsAreCaseSensitiveAndExact(t *testing.T) {
	for id, ok := range map[string]bool{
		ocTestID:                                true,
		"ses_" + strings.Repeat("a", 16):        true,
		"ses_" + strings.Repeat("Z", 40):        true,
		"ses_" + strings.Repeat("a", 15):        false,
		"ses_" + strings.Repeat("a", 41):        false,
		"ses_" + strings.Repeat("a", 20) + "-":  false,
		"ses_" + strings.Repeat("a", 20) + "_":  false,
		"ses_" + strings.Repeat("a", 20) + ".":  false,
		"SES_" + strings.Repeat("a", 20):        false,
		"msg_" + strings.Repeat("a", 20):        false,
		" ses_" + strings.Repeat("a", 20):       false,
		"ses_" + strings.Repeat("a", 20) + "\n": false,
		testID:                                  false,
		"":                                      false,
	} {
		if opencodeSessionID.MatchString(id) != ok || idShape("opencode", id) != ok {
			t.Fatalf("%q: want %v", id, ok)
		}
	}
	// The other harnesses still take only lowercase UUIDs.
	if idShape("qwen", strings.ToUpper(testOtherID)) || !idShape("qwen", testID) || idShape("claude", ocTestID) {
		t.Fatal("uuid harness id shape changed")
	}
}

func TestOpencodeHasNoFileReader(t *testing.T) {
	if _, err := NewReader("opencode", ocTestID, &memSource{}); !errors.Is(err, ErrHarness) {
		t.Fatalf("file reader for a database harness: %v", err)
	}
	if _, err := NewDBReader(testID, &OpencodeDB{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("db reader with a uuid: %v", err)
	}
	if _, err := NewDBReader(ocTestID, nil); !errors.Is(err, ErrRefused) {
		t.Fatalf("db reader with no database: %v", err)
	}
	if _, err := OpenSession(t.TempDir(), 1000, "opencode", ocTestID); !errors.Is(err, ErrHarness) {
		t.Fatalf("file opener for a database harness: %v", err)
	}
}

func TestOpencodeAdapterRecordsItsSource(t *testing.T) {
	if opencodeAdapter.tag != "opencode/1" || opencodeAdapter.tested != "1.19.6" {
		t.Fatalf("adapter %+v", opencodeAdapter)
	}
	if !strings.Contains(opencodeSchemaSource, "v1.19.6") || !strings.Contains(opencodeSchemaSource, "f4e363c8295fa90a03dddc451882fffe8fbce357") {
		t.Fatal(opencodeSchemaSource)
	}
	if !opencodeAdapter.supported("1.19.6") || !opencodeAdapter.supported("1.0.0") || opencodeAdapter.supported("2.4.5") || opencodeAdapter.supported("") {
		t.Fatal("supported versions changed")
	}
}
