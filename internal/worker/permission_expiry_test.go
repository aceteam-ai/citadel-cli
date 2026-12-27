package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
)

func TestApplyDeviceConfigExpiryRevokesLiveFileJobs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "example.txt"), []byte("permission expiry example"), 0600); err != nil {
		t.Fatal(err)
	}
	handlers := CreateLegacyHandlersWithOpts(LegacyHandlerOpts{
		WorkspaceDir: dir, ConfigDir: dir, PermissionsDir: dir,
		FilesEnabled: func() bool { return config.LoadPermissions(dir).Files },
	})
	var apply, read *LegacyHandlerAdapter
	for _, handler := range handlers {
		if adapter, ok := handler.(*LegacyHandlerAdapter); ok {
			switch adapter.jobType {
			case JobTypeApplyDeviceConfig:
				apply = adapter
			case JobTypeFileRead:
				read = adapter
			}
		}
	}
	if apply == nil || read == nil {
		t.Fatal("missing real config/file handlers")
	}
	deadline := time.Now().Add(time.Second)
	payload, err := json.Marshal(map[string]any{"filesEnabled": true, "expiresAt": map[string]string{"files": deadline.Format(time.RFC3339Nano)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apply.Execute(context.Background(), &Job{Type: JobTypeApplyDeviceConfig, SourceQueue: "jobs:v1:shell:test:node:expiry", Payload: map[string]any{"config": string(payload)}}, &NoOpStreamWriter{}); err != nil {
		t.Fatal(err)
	}
	job := &Job{Type: JobTypeFileRead, Payload: map[string]any{"path": "example.txt"}}
	if !read.CanHandle(job.Type) {
		t.Fatal("unexpired file grant not advertised")
	}
	result, err := read.Execute(context.Background(), job, &NoOpStreamWriter{})
	if err != nil || !strings.Contains(fmt.Sprint(result.Output), "permission expiry example") {
		t.Fatalf("unexpired file job: %+v %v", result, err)
	}
	time.Sleep(time.Until(deadline) + 10*time.Millisecond)
	if read.CanHandle(job.Type) {
		t.Fatal("expired file grant still advertised")
	}
	if _, err := read.Execute(context.Background(), job, &NoOpStreamWriter{}); shellRefusalReason(t, err) != "files_disabled" {
		t.Fatalf("expired file job: %v", err)
	}
	// The gate denied before the sweep; now make the persisted file agree.
	if err := config.RevertExpiredPermissions(dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "permissions.yaml"))
	if err != nil || !strings.Contains(string(raw), "files: false") || strings.Contains(string(raw), "expires_at:") {
		t.Fatalf("file did not revert: %s %v", raw, err)
	}
}

func TestBrowserPermissionExpiryIsIndependentOfDesktop(t *testing.T) {
	dir := t.TempDir()
	p := config.DefaultPermissions()
	p.Desktop = true
	deadline := time.Now().Add(200 * time.Millisecond)
	if err := p.SetSurface("browser", true, &deadline); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	opts := LegacyHandlerOpts{
		DesktopEnabled: func() bool { return config.LoadPermissions(dir).Desktop },
		BrowserEnabled: func() bool { return config.LoadPermissions(dir).Browser },
		DesktopPasscodeState: func() (jobs.PasscodeState, error) {
			return jobs.PasscodeState{Set: true, Check: func(string) jobs.PasscodeVerdict { return jobs.PasscodeMatch }}, nil
		},
	}
	adapter := newBrowserLegacyHandlerAdapter(JobTypeCobrowseSession, &TestLegacyHandler{output: "browser result"}, opts)
	job := &Job{Type: JobTypeCobrowseSession}
	if _, err := adapter.Execute(context.Background(), job, &NoOpStreamWriter{}); err != nil {
		t.Fatalf("unexpired browser job refused: %v", err)
	}
	time.Sleep(time.Until(deadline) + 10*time.Millisecond)
	if adapter.CanHandle(job.Type) {
		t.Fatal("expired browser still advertised")
	}
	if _, err := adapter.Execute(context.Background(), job, &NoOpStreamWriter{}); err == nil {
		t.Fatal("expired browser executed")
	}
	if !config.LoadPermissions(dir).Desktop {
		t.Fatal("browser deadline revoked real-screen grant")
	}
	if err := config.RevertExpiredPermissions(dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	if browserPermissionEnabled(opts) {
		t.Fatal("swept browser expiry resurrected through Desktop")
	}
	for _, kind := range []string{JobTypeCobrowse, JobTypeCobrowseSession, JobTypeCobrowseTask} {
		if refusal := (&registrationRefusals{opts: opts}).RefusalFor(kind); refusal == nil {
			t.Fatalf("missing expired %s refusal", kind)
		}
	}
}
