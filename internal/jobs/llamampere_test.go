package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/services"
)

func TestLlamAmpereStartRefusal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("managed CUDA engines start on Linux only")
	}
	orig := engineComputeCaps
	t.Cleanup(func() { engineComputeCaps = orig })
	h := NewServiceHandler(t.TempDir())
	h.gpuCount = func() int { return 1 }
	for _, tc := range []struct {
		caps []string
		want string
	}{{[]string{"8.6"}, ""}, {nil, ""}, {[]string{"8.9"}, "compute capability 8.6"}} {
		engineComputeCaps = func() []string { return tc.caps }
		got := h.cudaStartRefusal("llamampere")
		if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("caps %v: refusal = %q, want %q", tc.caps, got, tc.want)
		}
		if got := h.cudaStartRefusal("llamacpp"); got != "" {
			t.Errorf("llamacpp refused: %q", got)
		}
	}
}

// A llamampere deploy pulls the model repo and its embedding side file into
// llamacpp's directory, then resolves the repo id to the main model although
// the repo also ships a drafter.
func TestLlamAmperePullWithSideFileThenResolve(t *testing.T) {
	_, _, store, _ := newGGUFTestHandler(t)
	_, writeExe := fakeBinDir(t)
	writeExe("hf", `echo "$@" >> "$HOME/hf.args"
dir=""; next=""; inc=""
for a in "$@"; do
  if [ "$next" = "1" ]; then dir="$a"; next=""; continue; fi
  case "$a" in
    --local-dir) next=1 ;;
    --include=*) inc="${a#--include=}" ;;
  esac
done
case "$inc" in
  "") echo GGUF > "$dir/M-ATX.gguf"; echo GGUF > "$dir/M-Dflash2-Q5_K_M.gguf" ;;
  missing.gguf) ;;
  *) echo GGUF > "$dir/$inc" ;;
esac
`)
	origTree := hfRepoTreeFn
	t.Cleanup(func() { hfRepoTreeFn = origTree })
	hfRepoTreeFn = func(_ context.Context, repo string) ([]hfTreeEntry, error) {
		if repo == "org/side" {
			return []hfTreeEntry{{Type: "file", Path: "m_ple_q8_0.gguf", Size: 5}, {Type: "file", Path: "other.gguf", Size: 5}}, nil
		}
		return []hfTreeEntry{{Type: "file", Path: "M-ATX.gguf", Size: 5}, {Type: "file", Path: "M-Dflash2-Q5_K_M.gguf", Size: 5}}, nil
	}
	index := withTestCacheIndex(t)
	pull := func(ple string) ([]byte, error) {
		return (&ModelCachePullHandler{}).Execute(JobContext{}, makeJob(map[string]string{
			"engine": "llamampere", "model_name": "org/repo", "ple_file": ple,
		}))
	}

	out, err := pull("org/side/m_ple_q8_0.gguf")
	if err != nil {
		t.Fatalf("pull: %v (%s)", err, out)
	}
	var res modelCachePullResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	if res.Engine != "llamampere" || res.ModelName != "org/repo" || res.SizeBytes != 15 {
		t.Errorf("result = %+v, want llamampere org/repo with all 15 bytes", res)
	}
	if _, err := os.Stat(filepath.Join(store, "m_ple_q8_0.gguf")); err != nil {
		t.Errorf("side file missing from the shared store: %v", err)
	}
	if e, ok := index.Snapshot().LookupForEngine("llamacpp", "org/repo"); !ok || e.Engine != "llamampere" {
		t.Errorf("shared index entry = %+v, %v", e, ok)
	}
	if got, err := resolveServiceModelFile("llamampere", "org/repo"); err != nil || got != "M-ATX.gguf" {
		t.Errorf("resolved %q, %v; want the main model", got, err)
	}

	if _, err := pull("org/side/missing.gguf"); !errors.Is(err, services.ErrGGUFNotFound) {
		t.Errorf("absent side file: err = %v, want ErrGGUFNotFound", err)
	}
	if out, err := (&ModelCacheEvictHandler{}).Execute(JobContext{}, makeJob(map[string]string{
		"engine": "llamampere", "model_name": "m_ple_q8_0.gguf"})); err != nil {
		t.Errorf("evict: %v (%s)", err, out)
	}
}

func TestParsePLEFile(t *testing.T) {
	for _, bad := range []string{"x.gguf", "org/x.gguf", "org/repo/x.bin", "org/repo/../x.gguf", "org/repo/*.gguf", "/org/repo/x.gguf", "-o/repo/x.gguf"} {
		if _, err := parsePLEFile("llamampere", map[string]string{pleFilePayloadKey: bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := parsePLEFile("llamacpp", map[string]string{pleFilePayloadKey: "org/repo/x.gguf"}); err == nil {
		t.Error("llamacpp accepted a side file it cannot load")
	}
	if f, err := parsePLEFile("llamacpp", nil); f != nil || err != nil {
		t.Errorf("absent key = %v, %v", f, err)
	}
}
