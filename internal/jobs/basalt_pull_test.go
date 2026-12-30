package jobs

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/cacheindex"
	"github.com/aceteam-ai/citadel-cli/services"
)

const basaltTestRepo = "org/Qwen4-Basalt"

var basaltTestTree = []hfTreeEntry{
	{Type: "file", Path: "README.md", Size: 3},
	{Type: "file", Path: "Qwen4-NVFP4.basalt", Size: 8},
	{Type: "file", Path: "Qwen4-MXFP8.basalt", Size: 8},
}

// fakeBasaltDownloader writes content for each --include=<file> it is given, as
// `hf download --local-dir` would.
func fakeBasaltDownloader(t *testing.T, content string) {
	t.Helper()
	_, write := fakeBinDir(t)
	write("hf", `dir=
prev=
for arg in "$@"; do
  if [ "$prev" = "--local-dir" ]; then dir="$arg"; fi
  prev="$arg"
done
for arg in "$@"; do
  case "$arg" in --include=*) printf '`+content+`' > "$dir/${arg#--include=}" ;; esac
done
`)
}

func TestBasaltPullStartAndEvict(t *testing.T) {
	useModelStore(t, services.ModelStoreConfig{}, basaltTestTree, nil)
	dir := defaultBasaltCacheDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	InitCacheIndexStore(filepath.Join(t.TempDir(), cacheindex.FileName), nil)
	t.Cleanup(ResetCacheIndexStore)
	fakeBasaltDownloader(t, "packdata")
	pull := func(model string) ([]byte, error) {
		return (&ModelCachePullHandler{}).Execute(JobContext{}, pullJob("basalt", model, nil))
	}

	// Several packs and no choice between them: refuse, download nothing.
	if _, err := pull(basaltTestRepo); !errors.Is(err, services.ErrGGUFAmbiguous) {
		t.Fatalf("ambiguous pull: err = %v", err)
	}
	out, err := pull(basaltTestRepo + ":NVFP4")
	if err != nil {
		t.Fatalf("pull: %v\n%s", err, out)
	}
	var res modelCachePullResult
	if json.Unmarshal(out, &res) != nil || res.Engine != "basalt" || res.SizeBytes != 8 {
		t.Errorf("result = %s", out)
	}
	if entries, _ := filepath.Glob(filepath.Join(dir, "*")); len(entries) != 1 {
		t.Errorf("downloaded %v, want only the selected pack", entries)
	}

	// The repo id resolves while one pack is present and needs a choice after a
	// second pull, which must not forget the first.
	if got, err := resolveServiceModelFile("basalt", basaltTestRepo); err != nil || got != "Qwen4-NVFP4.basalt" {
		t.Errorf("start by repo id = %q, %v", got, err)
	}
	if _, err := pull(basaltTestRepo + ":MXFP8"); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveServiceModelFile("basalt", basaltTestRepo); !errors.Is(err, services.ErrGGUFAmbiguous) {
		t.Errorf("start by repo id with two packs: err = %v", err)
	}
	if got, err := resolveServiceModelFile("basalt", basaltTestRepo+":NVFP4"); err != nil || got != "Qwen4-NVFP4.basalt" {
		t.Errorf("start by repo:quant = %q, %v", got, err)
	}

	if _, err := (&ModelCacheEvictHandler{}).Execute(JobContext{}, pullJob("basalt", "Qwen4-NVFP4.basalt", nil)); err != nil {
		t.Fatalf("evict: %v", err)
	}
	if got, err := resolveServiceModelFile("basalt", basaltTestRepo); err != nil || got != "Qwen4-MXFP8.basalt" {
		t.Errorf("after evicting one pack, repo id = %q, %v", got, err)
	}
}

func TestBasaltPullRefusals(t *testing.T) {
	useModelStore(t, services.ModelStoreConfig{}, basaltTestTree, nil)
	if err := os.MkdirAll(defaultBasaltCacheDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBasaltDownloader(t, "cut")
	for name, tc := range map[string]struct {
		model   string
		payload map[string]string
		want    string
	}{
		"truncated download": {basaltTestRepo + ":NVFP4", nil, "is missing"},
		"no such pack":       {basaltTestRepo + ":BF16", nil, "no .basalt pack"},
		"unsafe repo":        {"../../etc:NVFP4", nil, "model store"},
		"pin without store":  {basaltTestRepo + ":NVFP4", map[string]string{"revision": "abc1234"}, "no model_store"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := (&ModelCachePullHandler{}).Execute(JobContext{}, pullJob("basalt", tc.model, tc.payload))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// Like the GGUF engines, a pull into a default store this process cannot write
// (a container runtime created it as root) is refused before any download.
func TestBasaltPullRefusesUnwritableDefaultStore(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs directory permissions that apply to this user")
	}
	useModelStore(t, services.ModelStoreConfig{}, basaltTestTree, nil)
	dir := defaultBasaltCacheDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	_, err := (&ModelCachePullHandler{}).Execute(JobContext{}, pullJob("basalt", basaltTestRepo+":NVFP4", nil))
	if !errors.Is(err, services.ErrEngineCacheDirNotWritable) {
		t.Fatalf("err = %v, want ErrEngineCacheDirNotWritable", err)
	}
}
