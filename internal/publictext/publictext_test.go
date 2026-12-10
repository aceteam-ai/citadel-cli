package publictext

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func findingsContain(fs []Finding, category string, line int) bool {
	for _, f := range fs {
		if f.Category == category && f.Line == line {
			return true
		}
	}
	return false
}

func TestCobrowseSessionID(t *testing.T) {
	tests := []struct {
		text  string
		found bool
	}{
		{"replayed session cb-0123456789abcdef during the demo", true},
		{"exactly twelve cb-0123456789ab matches", true},
		{"too short cb-0123456789a should not match", false},
		{"cb-0123456789abcdef0000fedcba at line start", true},
		{"no session ids here", false},
	}
	for _, tc := range tests {
		fs := Scan(tc.text, nil)
		if got := len(fs) > 0; got != tc.found {
			t.Errorf("Scan(%q): found=%v want=%v (%v)", tc.text, got, tc.found, fs)
		}
		if tc.found && !findingsContain(fs, CategoryCobrowseSession, 1) {
			t.Errorf("Scan(%q): missing cobrowse-session line 1 (%v)", tc.text, fs)
		}
	}
}

func TestNodeID(t *testing.T) {
	tests := []struct {
		text  string
		found bool
	}{
		{"restart the job on node 42", true},
		{"fails on node#1234", true},
		{"node-99 is down", true},
		{"1234 node drained yesterday", true},
		{"see node 0731 logs", true},
		{"the node is fine", false},
		{"modern node scheduling", false},
		{"12345678 is just a number about the node", false},
		{"1234 is far away from the node text", false},
	}
	for _, tc := range tests {
		fs := Scan(tc.text, nil)
		if got := len(fs) > 0; got != tc.found {
			t.Errorf("Scan(%q): found=%v want=%v (%v)", tc.text, got, tc.found, fs)
		}
		if tc.found && !findingsContain(fs, CategoryNodeID, 1) {
			t.Errorf("Scan(%q): missing node-id line 1 (%v)", tc.text, fs)
		}
	}
}

func TestPrivateIP(t *testing.T) {
	private := []string{
		"10.0.0.8", "10.255.255.255",
		"172.16.0.1", "172.31.255.255",
		"192.168.1.100",
		"100.64.0.1", "100.127.255.254",
		"dial 192.168.0.5:8080 failed",
	}
	public := []string{
		"8.8.8.8", "172.15.0.1", "172.32.0.1",
		"100.63.0.1", "100.128.0.1",
		"203.0.113.9",
		"999.1.1.1 is not an ip",
		"version 1.2.3.4 of the tool",
	}
	for _, s := range private {
		fs := Scan(s, nil)
		if !findingsContain(fs, CategoryPrivateIP, 1) {
			t.Errorf("Scan(%q): expected private-ip finding, got %v", s, fs)
		}
	}
	for _, s := range public {
		fs := Scan(s, nil)
		if findingsContain(fs, CategoryPrivateIP, 1) {
			t.Errorf("Scan(%q): unexpected private-ip finding: %v", s, fs)
		}
	}
}

func TestInternalHostname(t *testing.T) {
	tests := []struct {
		text  string
		found bool
	}{
		{"ssh build-7.internal and tail the log", true},
		{"connect to router.local", true},
		{"a.b.c.internal is deep", true},
		{"see example.com and docs.aceteam.dev", false},
		{"the word local is fine", false},
	}
	for _, tc := range tests {
		fs := Scan(tc.text, nil)
		if got := len(fs) > 0; got != tc.found {
			t.Errorf("Scan(%q): found=%v want=%v (%v)", tc.text, got, tc.found, fs)
		}
		if tc.found && !findingsContain(fs, CategoryInternalHost, 1) {
			t.Errorf("Scan(%q): missing internal-hostname line 1 (%v)", tc.text, fs)
		}
	}
}

func TestDenylistFromTempPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "deny.txt")
	content := "# comment line\nAcme Banking Corp\n\nStudy NORTHSTAR\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	terms, err := LoadDenylist(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(terms) != 2 || terms[0] != "Acme Banking Corp" || terms[1] != "Study NORTHSTAR" {
		t.Fatalf("LoadDenylist terms = %q", terms)
	}

	text := "intro line\nquoted acme banking corp in body\nnothing here\n"
	fs := Scan(text, terms)
	if len(fs) != 1 || !findingsContain(fs, CategoryDenylist, 2) {
		t.Fatalf("Scan findings = %v, want one denylist finding on line 2", fs)
	}

	// Missing denylist file is not an error.
	terms2, err := LoadDenylist(filepath.Join(dir, "missing.txt"))
	if err != nil || len(terms2) != 0 {
		t.Fatalf("LoadDenylist(missing) = %q, %v", terms2, err)
	}
}

func TestLineNumberAndCategories(t *testing.T) {
	text := strings.Join([]string{
		"clean line",
		"session cb-aaaaaaaaaaaa1111 leaked",
		"clean again",
		"host db.internal and 10.1.2.3",
	}, "\n")
	fs := Scan(text, nil)
	if !findingsContain(fs, CategoryCobrowseSession, 2) {
		t.Errorf("missing cobrowse-session line 2: %v", fs)
	}
	if !findingsContain(fs, CategoryInternalHost, 4) {
		t.Errorf("missing internal-hostname line 4: %v", fs)
	}
	if !findingsContain(fs, CategoryPrivateIP, 4) {
		t.Errorf("missing private-ip line 4: %v", fs)
	}
	if len(fs) != 3 {
		t.Errorf("expected 3 findings, got %v", fs)
	}
}

func TestFindingsNeverCarryMatchedText(t *testing.T) {
	secret := "cb-0123456789abcdef"
	fs := Scan("session "+secret+" leaked", nil)
	if len(fs) == 0 {
		t.Fatal("expected a finding")
	}
	for _, f := range fs {
		if strings.Contains(fmt.Sprint(f), secret) {
			t.Fatalf("finding %v echoes the matched text", f)
		}
	}
}

func TestEmptyText(t *testing.T) {
	if fs := Scan("", nil); len(fs) != 0 {
		t.Fatalf("Scan(\"\") = %v, want no findings", fs)
	}
}
