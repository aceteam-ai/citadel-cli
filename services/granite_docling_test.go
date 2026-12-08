package services

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// citadel-cli#2298: the granite-docling document_parse engine's compose file,
// port, cache and platform classification. The embedded-compose contract tests
// (loopback bind, known hashes, registry-qualified images, port collisions)
// cover it through their tables; this file pins what is specific to it.

var graniteDoclingImageRef = regexp.MustCompile(`^docker\.io/vllm/vllm-openai:nightly@sha256:[0-9a-f]{64}$`)

func TestGraniteDoclingComposeIsPinnedAndServesTheModelCardRecipe(t *testing.T) {
	svcs := composeServices(t, "compose/granite-docling.yml")
	svc, ok := svcs["granite-docling"]
	if !ok || len(svcs) != 1 {
		t.Fatalf("compose services = %v, want exactly granite-docling", svcs)
	}
	image, _ := svc["image"].(string)
	if !graniteDoclingImageRef.MatchString(image) {
		t.Errorf("image %q must be docker.io/vllm/vllm-openai:nightly@sha256:<digest>: a floating tag would let two nodes run different engines under one file", image)
	}
	if strings.Contains(GraniteDoclingCompose, "vllm-openai:latest") {
		t.Error("granite-docling must not use the latest tag")
	}

	entry, _ := svc["entrypoint"].([]any)
	if len(entry) != 2 || entry[0] != "vllm" || entry[1] != "serve" {
		t.Errorf("entrypoint = %v, want [vllm serve]", entry)
	}
	cmd, _ := svc["command"].(string)
	for _, want := range []string{
		"${GRANITE_DOCLING_MODEL:-ibm-granite/granite-docling-v2-2b}", // default is the 2B
		"--model-impl transformers",                                   // the model card's recipe
		"--port 8000",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command missing %q:\n%s", want, cmd)
		}
	}
	// The model is the first positional argument of `vllm serve`.
	if !strings.HasPrefix(strings.TrimSpace(cmd), "${GRANITE_DOCLING_MODEL:-") {
		t.Errorf("command must lead with the model: %s", cmd)
	}

	if !strings.Contains(GraniteDoclingCompose, "driver: nvidia") {
		t.Error("granite-docling needs the GPU reservation block")
	}
	vols, _ := svc["volumes"].([]any)
	if len(vols) != 1 || vols[0] != "~/citadel-cache/huggingface:/root/.cache/huggingface" {
		t.Errorf("volumes = %v, want the shared HF hub cache mount", vols)
	}
	if name, _ := svc["container_name"].(string); name != "citadel-granite-docling" {
		t.Errorf("container_name = %q", name)
	}
}

func TestGraniteDoclingPortAndEnvAreRegistered(t *testing.T) {
	if GraniteDoclingHostPort != 8218 {
		t.Errorf("GraniteDoclingHostPort = %d; changing it is a deliberate break for nodes that already run it", GraniteDoclingHostPort)
	}
	if got, ok := ManagedServiceHostPort("granite-docling"); !ok || got != GraniteDoclingHostPort {
		t.Errorf("ManagedServiceHostPort = %d %v", got, ok)
	}
	if got, ok := HostPortEnvVarName("granite-docling"); !ok || got != "CITADEL_GRANITE_DOCLING_HOST_PORT" {
		t.Errorf("HostPortEnvVarName = %q %v", got, ok)
	}
	want := "CITADEL_GRANITE_DOCLING_HOST_PORT=8218"
	found := false
	for _, e := range HostPortEnv() {
		if e == want {
			found = true
		}
	}
	if !found {
		t.Errorf("HostPortEnv() does not inject %s", want)
	}
	for svc, port := range ServiceHostPorts {
		if svc != "granite-docling" && port == GraniteDoclingHostPort {
			t.Errorf("port %d is also %s's", port, svc)
		}
	}
	if _, reserved := ReservedCitadelPorts[GraniteDoclingHostPort]; reserved {
		t.Errorf("port %d is reserved", GraniteDoclingHostPort)
	}
	if GraniteDoclingHostPort >= AppsPortRangeStart && GraniteDoclingHostPort <= AppsPortRangeEnd {
		t.Errorf("port %d is inside the apps allocation range", GraniteDoclingHostPort)
	}
}

func TestGraniteDoclingIsCUDAOnlyAndHFHubLayout(t *testing.T) {
	if VariantSupported("granite-docling", TargetLinuxCPU) || VariantSupported("granite-docling", TargetDarwinCPU) {
		t.Error("granite-docling is CUDA-only: never supported on linux-cpu or darwin-cpu")
	}
	for _, name := range availableServicesFor("darwin") {
		if name == "granite-docling" {
			t.Error("granite-docling must not be advertised on darwin")
		}
	}
	found := false
	for _, name := range availableServicesFor("linux") {
		found = found || name == "granite-docling"
	}
	if !found {
		t.Error("granite-docling must be available on linux")
	}
	if c := EngineCacheDirs["granite-docling"]; c.Dir != HFHubCacheDirName || c.Family != CacheFamilyHFHub {
		t.Errorf("cache = %+v, want the HF hub layout", c)
	}
}

// The smoke script rewrites a private copy of the compose file with plain
// string surgery. A cache directory or image containing sed metacharacters
// (`|`, `&`, backslash) must land in the copy exactly as given.
func TestSmokeScriptSubstitutionsAreLiteral(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()
	compose := filepath.Join(dir, "c.yml")
	src := "services:\n  granite-docling:\n    image: old/image:1\n    container_name: citadel-granite-docling\n" +
		"    volumes:\n      - ~/citadel-cache/huggingface:/root/.cache/huggingface\n    # image: stays\n"
	if err := os.WriteFile(compose, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	nasty := `/data/a|b&c\1 d/$HOME/*`
	script := `set -euo pipefail
export GRANITE_DOCLING_SMOKE_SOURCE_ONLY=1
. "$1"
set_yaml_value "$2" container_name "$3"
set_yaml_value "$2" image "$4"
replace_literal "$2" "~/citadel-cache/huggingface:" "$5:"
`
	out, err := exec.Command(bash, "-c", script, "bash", "../scripts/granite-docling-smoke.sh", compose, "citadel-smoke-1", `reg|x&y/img:tag@sha256:`+strings.Repeat("a", 64), nasty).CombinedOutput()
	if err != nil {
		t.Fatalf("script helpers failed: %v\n%s", err, out)
	}
	got, _ := os.ReadFile(compose)
	want := "services:\n  granite-docling:\n    image: reg|x&y/img:tag@sha256:" + strings.Repeat("a", 64) +
		"\n    container_name: citadel-smoke-1\n    volumes:\n      - " + nasty + ":/root/.cache/huggingface\n    # image: stays\n"
	if string(got) != want {
		t.Errorf("compose copy =\n%s\nwant\n%s", got, want)
	}
}
