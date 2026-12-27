package browsersteps

import "testing"

func TestAllowlistPermits(t *testing.T) {
	a := V1Allowlist()
	allowed := []string{
		"https://aceteam.ai/",
		"https://aceteam.ai",
		"https://app.aceteam.ai/flows?id=1#x",
		"https://APP.AceTeam.AI/",
		"https://aceteam.ai.:443/",
	}
	for _, u := range allowed {
		if !a.Permits(u) {
			t.Errorf("Permits(%q) = false", u)
		}
	}
	refused := []string{
		"http://aceteam.ai/",
		"https://aceteam.ai:8443/",
		"https://user@aceteam.ai/",
		"https://evilaceteam.ai/",
		"https://aceteam.ai.example.com/",
		"https://example.com/?u=aceteam.ai",
		"https://127.0.0.1/",
		"https://[::1]/",
		"https://2130706433/",
		"https://aceteam.ai\\@example.com/",
		"https://ace team.ai/",
		"javascript:alert(1)",
		"data:text/html,x",
		"file:///etc/passwd",
		"",
	}
	for _, u := range refused {
		if a.Permits(u) {
			t.Errorf("Permits(%q) = true", u)
		}
	}
}

func TestNewAllowlistRefusesBadEntries(t *testing.T) {
	for _, entry := range []string{"", "ai", "co.uk", "github.io", "AceTeam.ai", "127.0.0.1", "aceteam.ai.", "a..b"} {
		if _, err := NewAllowlist(entry); err == nil {
			t.Errorf("NewAllowlist(%q) accepted", entry)
		}
	}
	if _, err := NewAllowlist(); err == nil {
		t.Error("empty allowlist accepted")
	}
}
