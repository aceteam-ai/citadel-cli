package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
	"github.com/spf13/pflag"
)

func TestStorageProfileStateDirectory(t *testing.T) {
	dir := t.TempDir()
	if got, err := validateStorageStateDir(dir); err != nil || got != dir {
		t.Fatalf("state directory = %q, %v", got, err)
	}
	if _, err := validateStorageStateDir("relative"); err == nil {
		t.Fatal("relative state directory accepted")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err == nil {
		if _, err := validateStorageStateDir(link); err == nil {
			t.Fatal("symlink state directory accepted")
		}
	}
}

func TestStorageProfileRefusesSurfaceFlags(t *testing.T) {
	fs := pflag.NewFlagSet("work", pflag.ContinueOnError)
	fs.Bool("gateway", true, "")
	fs.Bool("no-services", false, "")
	fs.String("workspace", "", "")
	fs.Int("max-concurrency", 0, "")
	if err := fs.Parse([]string{"--gateway=false", "--workspace=/data", "--max-concurrency=2"}); err != nil {
		t.Fatal(err)
	}
	if got, want := storageRefusedWorkFlags(fs, nil), []string{"--gateway", "--max-concurrency"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("refused flags = %v, want %v", got, want)
	}
}

func TestStorageProfileHandlerAllowlist(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("safe object staging requires Linux")
	}
	workspace, state := t.TempDir(), t.TempDir()
	p := config.DefaultPermissions()
	p.Files = true
	if err := config.SavePermissions(state, p); err != nil {
		t.Fatal(err)
	}
	handlers, err := storageJobHandlers(workspace, state)
	if err != nil {
		t.Fatal(err)
	}
	runner := worker.NewRunner(nil, handlers, worker.RunnerConfig{})
	want := []string{worker.JobTypeFileList, worker.JobTypeFileReadRangeV2, worker.JobTypeObjectPull, worker.JobTypeResourceSnapshot}
	sort.Strings(want)
	got := runner.SupportedJobTypes()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("supported jobs = %v, want %v", got, want)
	}
	p.Files = false
	if err := config.SavePermissions(state, p); err != nil {
		t.Fatal(err)
	}
	got = runner.SupportedJobTypes()
	if !reflect.DeepEqual(got, []string{worker.JobTypeResourceSnapshot}) {
		t.Fatalf("jobs after file revocation = %v", got)
	}
}
