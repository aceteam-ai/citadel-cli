package localviewer

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The quickstart's "Use it from your phone" section quotes setup-page buttons
// in bold and states what leaves the PC. Pin both, so a renamed button or a
// softened privacy line fails here instead of drifting in the doc.
func TestQuickstartPhoneSectionMatchesSetupPage(t *testing.T) {
	doc, err := os.ReadFile("../../docs/local-browse-quickstart.md")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(doc), "\r\n", "\n")
	for _, lineEnding := range []struct {
		name string
		text string
	}{
		{name: "LF", text: text},
		{name: "CRLF", text: strings.ReplaceAll(text, "\n", "\r\n")},
	} {
		t.Run(lineEnding.name, func(t *testing.T) {
			checkQuickstartPhoneSection(t, lineEnding.text)
		})
	}
}

func checkQuickstartPhoneSection(t *testing.T, doc string) {
	t.Helper()
	text := strings.ReplaceAll(doc, "\r\n", "\n")
	const heading = "\n## Use it from your phone\n"
	start := strings.Index(text, heading)
	if start < 0 {
		t.Fatalf("quickstart has no %q section", strings.TrimSpace(heading))
	}
	section := text[start+len(heading):]
	if end := strings.Index(section, "\n## "); end >= 0 {
		section = section[:end]
	}

	for _, want := range []string{
		"No cookies or saved\n  logins leave the PC.",
		"the keys you type\n  in the AceTeam viewer (passwords included)",
		"A denial is final for that session",
		"An agent cannot approve its own\nactions.",
		"### Which approvals apply where",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("phone section is missing %q", want)
		}
	}

	setup, err := assets.ReadFile("assets/setup.html")
	if err != nil {
		t.Fatal(err)
	}
	// Bold text in this section names setup-page controls, except the step
	// titles of the session walkthrough and the "Stays/Travels" lead-ins.
	notLabels := map[string]bool{
		"Start.": true, "Approve.": true, "Log in yourself.": true, "Stop.": true,
		"Stays on the PC:": true, "Travels through AceTeam:": true,
	}
	labels := regexp.MustCompile(`\*\*([^*]+)\*\*`).FindAllStringSubmatch(section, -1)
	if len(labels) == 0 {
		t.Fatal("phone section quotes no setup-page labels")
	}
	for _, m := range labels {
		label := m[1]
		if notLabels[label] {
			continue
		}
		if !strings.Contains(string(setup), ">"+label+"<") && !strings.Contains(string(setup), "> "+label+"<") {
			t.Errorf("phone section quotes %q, which assets/setup.html does not show as a control label", label)
		}
	}
}
