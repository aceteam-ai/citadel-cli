package services

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// citadel-cli#2347: baidu/Unlimited-OCR's trust_remote_code modeling code imports
// addict and matplotlib, which the purpose-built vLLM image does not ship. The
// compose file therefore builds a small derived image whose base is pinned by
// digest (rather than pulling the floating :unlimited-ocr tag), and the derived
// Dockerfile must add both packages. This file pins that contract.

const unlimitedOCRPinnedBase = "docker.io/vllm/vllm-openai:unlimited-ocr@sha256:542961a42d9183813819a23ef3a8b50bfb4f5ef7b0fb4f8e4f56edd8445efb18"

func TestUnlimitedOCRComposeBuildsDerivedImageFromPinnedBase(t *testing.T) {
	svcs := composeServices(t, "compose/unlimited-ocr.yml")
	svc, ok := svcs["unlimited-ocr"]
	if !ok || len(svcs) != 1 {
		t.Fatalf("compose services = %v, want exactly unlimited-ocr", svcs)
	}

	build, _ := svc["build"].(map[string]any)
	if build == nil {
		t.Fatal("unlimited-ocr must build a derived image: the pinned upstream image lacks addict and matplotlib")
	}
	if got, _ := build["context"].(string); got != "./unlimited-ocr" {
		t.Errorf("build.context = %q, want ./unlimited-ocr", got)
	}
	if got, _ := build["dockerfile"].(string); got != "Dockerfile" {
		t.Errorf("build.dockerfile = %q, want Dockerfile", got)
	}

	// The local tag carries the pinned base's digest prefix, so bumping the base
	// changes the tag and forces `compose up` to rebuild the derived layer.
	image, _ := svc["image"].(string)
	const tagPrefix = "localhost/citadel-unlimited-ocr:"
	if !strings.HasPrefix(image, tagPrefix) {
		t.Errorf("image = %q, want a local build tag under %s", image, tagPrefix)
	}
	if got, want := strings.TrimPrefix(image, tagPrefix), unlimitedOCRBaseDigestTag(t, UnlimitedOCRDockerfile); got != want {
		t.Errorf("image tag = %q, want the first 12 hex digits of the Dockerfile's FROM digest %q; a base bump must update both", got, want)
	}

	// The compose file must not pull the floating upstream tag directly; only the
	// Dockerfile's digest-qualified FROM may name it.
	if strings.Contains(UnlimitedOCRCompose, "image: docker.io/vllm/vllm-openai:unlimited-ocr") {
		t.Error("compose must not pull the floating :unlimited-ocr tag; build from the digest-pinned base instead")
	}

	if !strings.Contains(UnlimitedOCRDockerfile, "FROM "+unlimitedOCRPinnedBase) {
		t.Errorf("derived Dockerfile must start FROM the digest-pinned base %s", unlimitedOCRPinnedBase)
	}
	fromLine := ""
	for _, line := range strings.Split(UnlimitedOCRDockerfile, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "FROM ") {
			fromLine = strings.TrimSpace(line)
			break
		}
	}
	if !strings.Contains(fromLine, "@sha256:") {
		t.Errorf("FROM must be digest-pinned, got %q", fromLine)
	}

	if !strings.Contains(UnlimitedOCRDockerfile, "pip install") {
		t.Error("derived Dockerfile must pip install the missing modeling-code packages")
	}
	for _, pkg := range []string{"addict", "matplotlib"} {
		if !strings.Contains(UnlimitedOCRDockerfile, pkg) {
			t.Errorf("derived Dockerfile does not install %s; the model fails to load without it", pkg)
		}
	}

	// The model still needs the OCR-specific flags, the HF cache mount and the
	// GPU reservation from the base template.
	cmd, _ := svc["command"].(string)
	for _, want := range []string{
		"--trust-remote-code",
		"--logits_processors vllm.model_executor.models.unlimited_ocr:NGramPerReqLogitsProcessor",
		"--no-enable-prefix-caching",
		"--mm-processor-cache-gb 0",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("command missing %q:\n%s", want, cmd)
		}
	}
	if !strings.Contains(UnlimitedOCRCompose, "driver: nvidia") {
		t.Error("unlimited-ocr needs the GPU reservation block")
	}
	vols, _ := svc["volumes"].([]any)
	if len(vols) != 1 || vols[0] != "~/citadel-cache/huggingface:/root/.cache/huggingface" {
		t.Errorf("volumes = %v, want the shared HF hub cache mount", vols)
	}
}

// unlimitedOCRBaseDigestTag returns the local image tag the compose file must
// carry for a Dockerfile: the first 12 hex digits of its FROM digest. Deriving
// it from the Dockerfile (citadel-cli#2840) means a base bump that forgets the
// compose tag fails here, instead of passing against a hardcoded old value.
func unlimitedOCRBaseDigestTag(t *testing.T, dockerfile string) string {
	t.Helper()
	for _, line := range strings.Split(dockerfile, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "FROM ") {
			continue
		}
		_, digest, ok := strings.Cut(line, "@sha256:")
		digest = strings.TrimSpace(digest)
		if !ok || len(digest) != 64 || strings.Trim(digest, "0123456789abcdef") != "" {
			t.Fatalf("FROM line %q is not pinned by a sha256 digest", line)
		}
		return digest[:12]
	}
	t.Fatal("Dockerfile has no FROM line")
	return ""
}

func TestUnlimitedOCRBaseDigestTag(t *testing.T) {
	other := "FROM docker.io/vllm/vllm-openai:unlimited-ocr@sha256:" + "0123456789ab" + strings.Repeat("c", 52)
	if got := unlimitedOCRBaseDigestTag(t, "# c\n"+other+"\nRUN true\n"); got != "0123456789ab" {
		t.Errorf("tag = %q, want 0123456789ab", got)
	}
}

// The manual GPU smoke script is the pre-release check for the ImportError. It
// lives in scripts/ beside the other smoke scripts, so pin that it stays
// present, executable, and actually builds the derived image.
func TestUnlimitedOCRSmokeScriptBuildsDerivedImage(t *testing.T) {
	path := filepath.Join("..", "scripts", "unlimited-ocr-smoke.sh")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("missing %s: %v", path, err)
	}
	if info.Mode()&0o111 == 0 {
		t.Errorf("%s is not executable", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--build", "CITADEL_UNLIMITED_OCR_HOST_PORT", "/v1/models", "services/compose/unlimited-ocr"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("smoke script missing %q", want)
		}
	}
}

func TestWriteAuxFilesMaterializesUnlimitedOCRDockerfile(t *testing.T) {
	aux, ok := ServiceAuxFiles["unlimited-ocr"]
	if !ok {
		t.Fatal("ServiceAuxFiles missing unlimited-ocr; the derived Dockerfile would never materialize")
	}
	want := filepath.Join("unlimited-ocr", "Dockerfile")
	if _, ok := aux[want]; !ok {
		t.Fatalf("ServiceAuxFiles[unlimited-ocr] missing %s", want)
	}

	dir := t.TempDir()
	if err := WriteAuxFiles(dir, "unlimited-ocr"); err != nil {
		t.Fatalf("WriteAuxFiles(unlimited-ocr): %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, want))
	if err != nil {
		t.Fatalf("expected %s to exist: %v", want, err)
	}
	if string(data) != UnlimitedOCRDockerfile {
		t.Error("materialized Dockerfile does not match the embedded one")
	}
}
