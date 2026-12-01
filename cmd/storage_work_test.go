package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

func TestStorageProfileFakeCoordinatorDelivery(t *testing.T) {
	queue := nodeQueueName("synthetic", "fixture")
	gotQueue := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/fabric/redis/ping":
			w.WriteHeader(http.StatusOK)
		case "/api/fabric/redis/jobs/consume":
			var request struct {
				Queue string `json:"queue"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			gotQueue <- request.Queue
			_, _ = w.Write([]byte(`{"messages":[{"id":"1-0","data":{"jobId":"synthetic-job","type":"FILE_LIST","payload":"{}"}}]}`))
		default:
			t.Errorf("unexpected coordinator path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	source := worker.NewAPISource(worker.APISourceConfig{
		BaseURL: server.URL, Token: "synthetic-token",
		PinnedQueue: queue, QueueNames: []string{queue}, BlockMs: 1,
		LogFn: func(string, string) {},
	})
	defer source.Close()
	ctx := context.Background()
	if err := source.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	job, err := source.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if job == nil || job.Type != worker.JobTypeFileList {
		t.Fatalf("delivered job = %v", job)
	}
	if got := <-gotQueue; got != queue {
		t.Fatalf("consumed %q, want %q", got, queue)
	}
}
