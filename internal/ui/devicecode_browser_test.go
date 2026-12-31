package ui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestBrowserVerificationURLCarriesNoCode(t *testing.T) {
	cases := map[string]string{
		"https://example.test/device":                    "https://example.test/device",
		"https://example.test/device?code=ABCD-1234":     "https://example.test/device",
		"https://example.test/device?code=ABCD-1234&v=1": "https://example.test/device",
		"https://example.test/device#code=ABCD-1234":     "https://example.test/device",
		"https://example.test/device?x=1#frag":           "https://example.test/device",
	}
	for in, want := range cases {
		if got := BrowserVerificationURL(in); got != want {
			t.Errorf("BrowserVerificationURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestOpenBrowserKeepsTheCodeOffTheCommandLine: the 'b' key hands the opener
// the bare verification URI, never the user code, because the opener's argv
// is readable by other local users.
func TestOpenBrowserKeepsTheCodeOffTheCommandLine(t *testing.T) {
	const code = "WXYZ-9876"
	var opened []string
	prev := openBrowser
	openBrowser = func(u string) error { opened = append(opened, u); return nil }
	t.Cleanup(func() { openBrowser = prev })

	m := NewDeviceCodeModel(code, "https://example.test/device", 600)
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("b")})
	if len(opened) != 1 {
		t.Fatalf("opener calls: %v", opened)
	}
	if strings.Contains(opened[0], code) || opened[0] != "https://example.test/device" {
		t.Fatalf("opener got %q", opened[0])
	}
	// The code is still shown in the terminal.
	if !strings.Contains(m.View(), code) {
		t.Fatal("view no longer shows the user code")
	}
}
