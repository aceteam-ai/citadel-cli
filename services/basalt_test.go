package services

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// citadel-cli#2613: what is specific to the basalt engine. The embedded-compose
// contract tests (loopback bind, known hashes, ports, caches) cover the rest.

func TestBasaltImageInputsArePinned(t *testing.T) {
	digest := regexp.MustCompile(`@sha256:[0-9a-f]{64}( AS [a-z]+)?$`)
	froms := 0
	for _, line := range strings.Split(BasaltDockerfile, "\n") {
		if strings.HasPrefix(line, "FROM ") {
			froms++
			if !digest.MatchString(line) {
				t.Errorf("base image is not pinned by digest: %s", line)
			}
		}
	}
	if froms != 2 {
		t.Errorf("found %d FROM lines, want 2", froms)
	}
	for _, arch := range []string{"AMD64", "ARM64"} {
		if !regexp.MustCompile(`(?m)^ARG BASALT_SHA256_` + arch + `=[0-9a-f]{64}$`).MatchString(BasaltDockerfile) {
			t.Errorf("no pinned %s archive sum", arch)
		}
	}
	for _, want := range []string{"sha256sum -c -", "uv sync --locked", "\nUSER basalt\n"} {
		if !strings.Contains(BasaltDockerfile, want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
	m := regexp.MustCompile(`(?m)^ARG BASALT_VERSION=(v[0-9.]+)$`).FindStringSubmatch(BasaltDockerfile)
	if m == nil {
		t.Fatal("no pinned BASALT_VERSION")
	}
	image, _ := composeServices(t, "compose/basalt.yml")["basalt"]["image"].(string)
	if image != "localhost/citadel-basalt:"+m[1] {
		t.Errorf("image tag %q does not carry the pinned version %s, so a bump would reuse the old image", image, m[1])
	}
}

func TestBasaltComposeCommand(t *testing.T) {
	cmd, _ := composeServices(t, "compose/basalt.yml")["basalt"]["command"].(string)
	for _, want := range []string{
		"--model /models/${BASALT_MODEL:-Qwen4-35B-A3B-NVFP4.basalt}",
		"--alias ${BASALT_MODEL:-Qwen4-35B-A3B-NVFP4.basalt}",
		"--health-loading 503",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command lacks %q: %s", want, cmd)
		}
	}
}

func TestComputeCapGate(t *testing.T) {
	names := []string{"basalt", "vllm"}
	for _, tc := range []struct {
		caps    []string
		offered bool
		refused bool
	}{
		{[]string{"12.0"}, true, false},
		{[]string{"12.1"}, true, false},
		{[]string{"12.0", "8.6"}, true, false},
		{[]string{"8.6", "12.0"}, false, true}, // the engine runs on the first GPU
		{[]string{"8.9"}, false, true},
		{[]string{"13.0"}, false, true},
		{[]string{"1.2"}, false, true},
		{nil, false, false}, // unknown: not offered, but a start is attempted
		{[]string{"[N/A]"}, false, false},
	} {
		caps := func() []string { return tc.caps }
		got := FilterByComputeCap(names, caps)
		if slices.Contains(got, "basalt") != tc.offered || !slices.Contains(got, "vllm") {
			t.Errorf("caps %v: offered %v", tc.caps, got)
		}
		if refusal := ComputeCapStartRefusal("basalt", caps); (refusal != "") != tc.refused {
			t.Errorf("caps %v: refusal %q", tc.caps, refusal)
		}
	}
	probe := func() []string { t.Error("probed for an engine with no requirement"); return nil }
	if ComputeCapStartRefusal("vllm", probe) != "" || len(FilterByComputeCap([]string{"vllm"}, probe)) != 1 {
		t.Error("an engine with no requirement was withheld")
	}
}
