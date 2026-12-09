package localmodels

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func fixtureEngineZIP(t *testing.T, files map[string]string, symlink string) []byte {
	t.Helper()
	var out bytes.Buffer
	writer := zip.NewWriter(&out)
	for name, contents := range files {
		member, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := member.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	if symlink != "" {
		header := &zip.FileHeader{Name: symlink}
		header.SetMode(os.ModeSymlink | 0777)
		if _, err := writer.CreateHeader(header); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestExtractWindowsEngineZIP(t *testing.T) {
	for _, tc := range []struct {
		name, member string
		symlink      string
		wantError    bool
	}{
		{name: "release binary", member: "build/bin/Release/llama-server.exe"},
		{name: "runtime DLL", member: "build/bin/cudart/cublas64_12.dll"},
		{name: "parent traversal", member: "../llama-server.exe", wantError: true},
		{name: "nested traversal", member: "build/bin/Release/../llama-server.exe", wantError: true},
		{name: "absolute path", member: "/llama-server.exe", wantError: true},
		{name: "Windows path", member: "C:\\llama-server.exe", wantError: true},
		{name: "unknown file", member: "build/bin/Release/readme.txt", wantError: true},
		{name: "symlink", member: "llama-server.exe", symlink: "escape.dll", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := fixtureEngineZIP(t, map[string]string{tc.member: "binary"}, tc.symlink)
			dir := t.TempDir()
			err := ExtractWindowsEngineZIP(bytes.NewReader(archive), int64(len(archive)), dir)
			if (err != nil) != tc.wantError {
				t.Fatalf("ExtractWindowsEngineZIP() error = %v, want error = %v", err, tc.wantError)
			}
			if err == nil {
				name := filepath.Base(tc.member)
				got, readErr := os.ReadFile(filepath.Join(dir, name))
				if readErr != nil || string(got) != "binary" {
					t.Fatalf("extracted %q = %q, %v", name, got, readErr)
				}
			}
		})
	}
}

func TestExtractWindowsEngineZIPRejectsDuplicateWindowsNames(t *testing.T) {
	archive := fixtureEngineZIP(t, map[string]string{
		"build/bin/Release/llama-server.exe": "one",
		"build/bin/Release/LLAMA-SERVER.EXE": "two",
	}, "")
	if err := ExtractWindowsEngineZIP(bytes.NewReader(archive), int64(len(archive)), t.TempDir()); err == nil {
		t.Fatal("expected case-insensitive duplicate refusal")
	}
}

func TestExtractWindowsEngineZIPPinnedCPULayoutSkipsLicense(t *testing.T) {
	archive := fixtureEngineZIP(t, map[string]string{
		"build/bin/Release/llama-server.exe":    "server",
		"build/bin/Release/ggml.dll":            "library",
		"build/bin/Release/LICENSE-LLVM-OpenMP": "license",
	}, "")
	dir := t.TempDir()
	if err := ExtractWindowsEngineZIP(bytes.NewReader(archive), int64(len(archive)), dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"llama-server.exe", "ggml.dll"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "LICENSE-LLVM-OpenMP")); !os.IsNotExist(err) {
		t.Fatalf("license was extracted: %v", err)
	}

	onlyLicense := fixtureEngineZIP(t, map[string]string{"LICENSE-LLVM-OpenMP": "license"}, "")
	if err := ExtractWindowsEngineZIP(bytes.NewReader(onlyLicense), int64(len(onlyLicense)), t.TempDir()); err == nil {
		t.Fatal("license-only archive was accepted")
	}
}
