//go:build linux

package localmodels

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestProbeGGUFGPULinux(t *testing.T) {
	bin := t.TempDir()
	tool := filepath.Join(bin, "nvidia-smi")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"+
		"[ \"$1\" = '--query-gpu=memory.free,driver_version' ] || exit 1\n"+
		"[ \"$2\" = '--format=csv,noheader,nounits' ] || exit 1\n"+
		"printf '4096, 550.54\\n8192, 555.12\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	got := probeGGUFGPU(context.Background())
	if got.GPUFreeBytes != 8192<<20 || got.Driver != "nvidia-555.12" {
		t.Fatalf("GPU probe = %+v", got)
	}
}

func TestProbeGGUFGPULinuxRejectsUnknown(t *testing.T) {
	bin := t.TempDir()
	tool := filepath.Join(bin, "nvidia-smi")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nprintf 'N/A, 555.12\\n4096, unknown\\n0, 555.12\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if got := probeGGUFGPU(context.Background()); got.GPUFreeBytes != 0 || got.Driver != "" {
		t.Fatalf("unknown GPU probe = %+v", got)
	}
}
