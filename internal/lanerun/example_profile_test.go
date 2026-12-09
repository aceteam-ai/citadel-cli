package lanerun

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const exampleProfilePath = "testdata/lane-profile-example.yaml"

func exampleProfile(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(exampleProfilePath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// The documented example is the fixture: docs/lane-run.md carries the same
// bytes in its fenced block, so the doc cannot drift from what the parser
// accepts.
func TestLaneProfileExampleDocMatchesFixture(t *testing.T) {
	doc, err := os.ReadFile("../../docs/lane-run.md")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile("(?s)<!-- lane-profile-example:begin -->\n```yaml\n(.*?)```\n<!-- lane-profile-example:end -->")
	m := re.FindSubmatch(doc)
	if m == nil {
		t.Fatal("docs/lane-run.md has no marked example block")
	}
	if string(m[1]) != string(exampleProfile(t)) {
		t.Fatal("the example block in docs/lane-run.md differs from " + exampleProfilePath)
	}
	if len(re.FindAll(doc, -1)) != 1 {
		t.Fatal("more than one marked example block")
	}
}

// The example names an OpenAI-compatible harness that is not marked supported in
// the shipped registry, so it is refused with exactly that reason today; with
// the harness swapped for the supported fixture entry the same bytes parse, so
// every other field of the example is valid under the strict parser.
func TestLaneProfileExampleParsesOnceAnEntryIsSupported(t *testing.T) {
	raw := exampleProfile(t)
	if _, err := ParseProfiles(raw, shippedRegistry(t)); err == nil || reasonOf(t, err) != ReasonGatewayWireUnsupported {
		t.Fatalf("shipped registry: err = %v, want gateway_wire_unsupported", err)
	}
	swapped := []byte(strings.Replace(string(raw), "harness: qwen", "harness: claude", 1))
	if string(swapped) == string(raw) {
		t.Fatal("fixture has no harness: qwen line")
	}
	set, err := ParseProfiles(swapped, supportedRegistry(t))
	if err != nil {
		t.Fatalf("example with a supported entry: %v", err)
	}
	p, err := set.Lookup("gateway-example")
	if err != nil {
		t.Fatal(err)
	}
	if p.Class != ClassQuarantined || !p.PrivateRepo || p.Repo.Toolchain != "go" || p.CredentialRef != "example-lane-key" {
		t.Fatalf("unexpected profile %+v", p)
	}
}

func TestLaneProfileExampleIsQuarantinedAndCarriesNoCommandOrSecret(t *testing.T) {
	raw := string(exampleProfile(t))
	for _, banned := range []string{"command", "script", "setup:", "test_command", "soft_", "http://", "https://", "sk-", "ghp_", "/home/", "@"} {
		if strings.Contains(raw, banned) {
			t.Errorf("example contains %q", banned)
		}
	}
	if !strings.Contains(raw, "class: quarantined") {
		t.Error("example is not class quarantined")
	}
	// Any other class is refused by the parser, so the example cannot be edited
	// into a trusted lane.
	trusted := []byte(strings.Replace(raw, "class: quarantined", "class: trusted", 1))
	if _, err := ParseProfiles(trusted, supportedRegistry(t)); err == nil || reasonOf(t, err) != ReasonProfileClass {
		t.Fatalf("trusted class: %v", err)
	}
}
