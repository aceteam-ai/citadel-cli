package localmodels

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBasaltArchivesArePinnedAndMapped(t *testing.T) {
	want := map[string]string{
		"basalt-v0.11.0-windows-x64/bin/basalt.exe":                           "bin/basalt.exe",
		"basalt-v0.11.0-windows-x64/uv.lock":                                  "uv.lock",
		"libcublas-windows-x86_64-13.1.0.3-archive/bin/x64/cublas64_13.dll":   "bin/cublas64_13.dll",
		"libcublas-windows-x86_64-13.1.0.3-archive/bin/x64/cublasLt64_13.dll": "bin/cublasLt64_13.dll",
		"libcublas-windows-x86_64-13.1.0.3-archive/bin/x64/nvblas64_13.dll":   "",
		"uv.exe":  "uv/uv.exe",
		"uvx.exe": "",
	}
	for member, dest := range want {
		got := ""
		for _, archive := range basaltArchives() {
			got += archive.Dest(member)
		}
		if got != dest {
			t.Errorf("%s goes to %q, want %q", member, got, dest)
		}
	}
	for _, archive := range basaltArchives() {
		address, err := url.Parse(archive.Address)
		if err != nil || !basaltAssetHost(address) || archive.Size <= 0 || len(archive.SHA256) != 64 {
			t.Errorf("bad pin: %+v", archive.EngineAsset)
		}
	}
	for _, refused := range []string{"http://developer.download.nvidia.com/x", "https://developer.download.nvidia.com.example.com/x"} {
		if address, _ := url.Parse(refused); basaltAssetHost(address) {
			t.Errorf("accepted %s", refused)
		}
	}
	for _, refused := range []*url.URL{nil, {Scheme: "https", Host: "developer.download.nvidia.com", Fragment: "fragment"}} {
		if basaltAssetHost(refused) {
			t.Errorf("accepted invalid asset URL: %v", refused)
		}
	}
}

func fixtureBasaltArchive(t *testing.T, files map[string]string, symlink string) (basaltArchive, []byte) {
	t.Helper()
	data := fixtureEngineZIP(t, files, symlink)
	return basaltArchive{
		EngineAsset: EngineAsset{Name: "fixture.zip", Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))},
		Dest: func(member string) string {
			rel, _ := strings.CutPrefix(member, "top/")
			return rel
		},
	}, data
}

func TestInstallBasaltPublishesOnlyAWorkingInstall(t *testing.T) {
	good := map[string]string{"top/bin/basalt.exe": "engine", "top/serve/api/x.py": "code"}
	for _, tc := range []struct {
		name      string
		files     map[string]string
		symlink   string
		corrupt   bool
		pythonErr error
		smokeErr  error
		ok        bool
	}{
		{name: "valid", files: good, ok: true},
		{name: "changed archive", files: good, corrupt: true},
		{name: "python fails", files: good, pythonErr: errors.New("no")},
		{name: "doctor refuses", files: good, smokeErr: errors.New("no Blackwell GPU")},
		{name: "no engine", files: map[string]string{"top/README.md": "x"}},
		{name: "escaping member", files: map[string]string{"top/bin/basalt.exe": "x", "top/../../evil": "x"}},
		{name: "drive member", files: map[string]string{"top/bin/basalt.exe": "x", "top/C:evil": "x"}},
		{name: "symlink member", files: good, symlink: "top/link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive, data := fixtureBasaltArchive(t, tc.files, tc.symlink)
			root := filepath.Join(t.TempDir(), "basalt")
			server, err := installBasalt(context.Background(), root, []basaltArchive{archive}, basaltInstallSteps{
				download: func(_ context.Context, _ basaltArchive, w io.Writer) error {
					payload := bytes.Clone(data)
					if tc.corrupt {
						payload[0] ^= 1
					}
					_, err := w.Write(payload)
					return err
				},
				python: func(_ context.Context, gotRoot, dir string) error {
					if gotRoot != root || filepath.Dir(dir) != root {
						t.Errorf("python step got %q, %q", gotRoot, dir)
					}
					return tc.pythonErr
				},
				smoke: func(context.Context, string) error { return tc.smokeErr },
			})
			if (err == nil) != tc.ok {
				t.Fatalf("server = %q, err = %v", server, err)
			}
			entries, _ := os.ReadDir(root)
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".stage-") {
					t.Errorf("staging directory left behind")
				}
			}
			_, statErr := os.Stat(BasaltServerPath(root))
			if (statErr == nil) != tc.ok {
				t.Errorf("published = %v, want %v", statErr == nil, tc.ok)
			}
			if tc.ok {
				if code, err := os.ReadFile(filepath.Join(root, BasaltBuild, "serve", "api", "x.py")); err != nil || string(code) != "code" {
					t.Errorf("nested file = %q, %v", code, err)
				}
				if _, err := installBasalt(context.Background(), root, nil, basaltInstallSteps{}); err == nil {
					t.Error("installed over an existing engine")
				}
			}
		})
	}
}

func TestBasaltRunPosture(t *testing.T) {
	args, err := BasaltRunArgs("m.basalt", "key.txt", 9000)
	if err != nil || args[0] != "serve" {
		t.Fatalf("args = %v, %v", args, err)
	}
	line := strings.Join(args, " ")
	for _, want := range []string{"--host 127.0.0.1", "--port 9000", "--api-key-file key.txt", "--health-loading 503"} {
		if !strings.Contains(line, want) {
			t.Errorf("args lack %q: %s", want, line)
		}
	}
	if _, err := BasaltRunArgs("m.basalt", "", 9000); err == nil {
		t.Error("accepted a run without an API key file")
	}

	t.Setenv("PYTHONPATH", "elsewhere")
	t.Setenv("BASALT_LOG_COLORS", "on")
	t.Setenv("UV_PROJECT_ENVIRONMENT", "elsewhere")
	command := basaltPythonCommand(context.Background(), "root", "stage")
	for _, item := range command.Env {
		key, _, _ := strings.Cut(item, "=")
		if key == "PYTHONPATH" || key == "BASALT_LOG_COLORS" || key == "UV_PROJECT_ENVIRONMENT" {
			t.Errorf("environment passes %s", key)
		}
	}
	if !slices.Contains(command.Args, "--locked") || !slices.Contains(command.Env, "UV_PYTHON_INSTALL_DIR="+filepath.Join("root", "python")) {
		t.Errorf("python command = %v", command.Args)
	}
}
