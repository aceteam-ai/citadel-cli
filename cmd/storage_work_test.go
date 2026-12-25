package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
	"github.com/spf13/pflag"
)

func TestStorageProfileStateDirectory(t *testing.T) {
	dir := privateTempDir(t)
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
	want := []string{worker.JobTypeFileList, worker.JobTypeFileReadBytes, worker.JobTypeFileReadRangeV2, worker.JobTypeObjectPull, worker.JobTypeFileWriteChunk, worker.JobTypeResourceSnapshot}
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

func TestStorageProfileServesBoundedWholeFileRead(t *testing.T) {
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
	var read worker.JobHandler
	for _, h := range handlers {
		if h.CanHandle(worker.JobTypeFileReadBytes) {
			read = h
			break
		}
	}
	if read == nil {
		t.Fatal("storage profile does not serve the platform binary-read job")
	}
	small := filepath.Join(workspace, "small.bin")
	if err := os.WriteFile(small, []byte("binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := read.Execute(context.Background(), &worker.Job{
		ID: "synthetic-read", Type: worker.JobTypeFileReadBytes,
		Payload: map[string]any{"path": small},
	}, nil)
	if err != nil || result.Status != worker.JobStatusSuccess {
		t.Fatalf("small whole-file read = %v, %v", result, err)
	}

	large := filepath.Join(workspace, "large.bin")
	f, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(storageBinaryReadMaxBytes + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	_, err = read.Execute(context.Background(), &worker.Job{
		ID: "synthetic-large", Type: worker.JobTypeFileReadBytes,
		Payload: map[string]any{"path": large, "max_bytes": storageBinaryReadMaxBytes * 2},
	}, nil)
	want := fmt.Sprintf("exceeds max_bytes %d", storageBinaryReadMaxBytes)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("large whole-file read err = %v, want the 8 MiB size bound (%q)", err, want)
	}
}

func TestStorageProfileObjectPullChecksLiveFilesPermission(t *testing.T) {
	state := t.TempDir()
	p := config.DefaultPermissions()
	p.Files = true
	if err := config.SavePermissions(state, p); err != nil {
		t.Fatal(err)
	}
	pull := storageObjectPullHandler(t.TempDir(), state)
	if pull.Enabled == nil || !pull.Enabled() {
		t.Fatal("OBJECT_PULL did not receive the live Files permission")
	}
	gate := storageFileGate{inner: worker.NewLegacyHandlerAdapter(worker.JobTypeObjectPull, pull), dir: state, typeName: worker.JobTypeObjectPull}
	if caps, ok := gate.DeclaredCapabilities(worker.JobTypeObjectPull); !ok || caps.Lane != jobs.LaneHeavy || !caps.CooperativeCancel {
		t.Fatalf("OBJECT_PULL lifecycle declaration = %+v, %v", caps, ok)
	}
	p.Files = false
	if err := config.SavePermissions(state, p); err != nil {
		t.Fatal(err)
	}
	if pull.Enabled() {
		t.Fatal("OBJECT_PULL permission stayed enabled after revocation")
	}
	if err := os.Remove(filepath.Join(state, "permissions.yaml")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if pull.Enabled() {
		t.Fatal("OBJECT_PULL permission failed open on unreadable state")
	}
}

type storageCancelSource struct {
	cancelled atomic.Bool
	delivered bool
	acked     chan struct{}
}

func (*storageCancelSource) Name() string                                   { return "synthetic" }
func (*storageCancelSource) Connect(context.Context) error                  { return nil }
func (*storageCancelSource) Close() error                                   { return nil }
func (*storageCancelSource) Nack(context.Context, *worker.Job, error) error { return nil }
func (*storageCancelSource) Fail(context.Context, *worker.Job, error, map[string]any) error {
	return nil
}
func (s *storageCancelSource) Ack(context.Context, *worker.Job) error {
	close(s.acked)
	return nil
}
func (s *storageCancelSource) IsJobCancelled(context.Context, string) bool {
	return s.cancelled.Load()
}
func (s *storageCancelSource) Next(ctx context.Context) (*worker.Job, error) {
	if !s.delivered {
		s.delivered = true
		return &worker.Job{ID: "synthetic-transfer", Type: worker.JobTypeObjectPull}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

type storageCancelProbe struct {
	started chan struct{}
	stopped chan struct{}
}

func (*storageCancelProbe) Capabilities() jobs.JobCapabilities {
	return jobs.JobCapabilities{CooperativeCancel: true}
}
func (h *storageCancelProbe) Execute(ctx jobs.JobContext, _ *nexus.Job) ([]byte, error) {
	close(h.started)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ctx.CancelRequestedNow() {
			close(h.stopped)
			return []byte(`{}`), nil
		}
		select {
		case <-ctx.Context().Done():
			return nil, ctx.Context().Err()
		case <-ticker.C:
		}
	}
}

func TestStorageProfileRunnerCancelsInFlightObjectPull(t *testing.T) {
	state := t.TempDir()
	p := config.DefaultPermissions()
	p.Files = true
	if err := config.SavePermissions(state, p); err != nil {
		t.Fatal(err)
	}
	probe := &storageCancelProbe{started: make(chan struct{}), stopped: make(chan struct{})}
	inner := worker.NewLegacyHandlerAdapter(worker.JobTypeObjectPull, probe)
	gate := storageFileGate{inner: inner, dir: state, typeName: worker.JobTypeObjectPull}
	if caps, ok := gate.DeclaredCapabilities(worker.JobTypeObjectPull); !ok || !caps.CooperativeCancel {
		t.Fatalf("OBJECT_PULL declaration = %+v, %v", caps, ok)
	}
	if _, ok := gate.DeclaredCapabilities(worker.JobTypeFileList); ok {
		t.Fatal("wrapper claimed another job type")
	}
	source := &storageCancelSource{acked: make(chan struct{})}
	runner := worker.NewRunner(source, []worker.JobHandler{gate}, worker.RunnerConfig{WorkerID: "synthetic"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- runner.Run(ctx) }()
	select {
	case <-probe.started:
	case <-time.After(3 * time.Second):
		t.Fatal("OBJECT_PULL did not start")
	}
	source.cancelled.Store(true)
	select {
	case <-probe.stopped:
	case <-time.After(4 * time.Second):
		t.Fatal("in-flight OBJECT_PULL did not observe cooperative cancellation")
	}
	select {
	case <-source.acked:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled OBJECT_PULL was not acknowledged")
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("storage runner did not stop")
	}
	p.Files = false
	if err := config.SavePermissions(state, p); err != nil {
		t.Fatal(err)
	}
	if caps, ok := gate.DeclaredCapabilities(worker.JobTypeObjectPull); !ok || !caps.CooperativeCancel {
		t.Fatal("permission revocation hid the static cancellation declaration")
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
