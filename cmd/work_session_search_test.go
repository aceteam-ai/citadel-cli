package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
	"gopkg.in/yaml.v3"
)

func TestSessionSearchPinnedOwnerFromDeviceConfig(t *testing.T) {
	const owner = "123e4567-e89b-42d3-a456-426614174000"
	if got := sessionSearchPinnedOwner(nil); got != "" {
		t.Fatalf("nil config pin = %q", got)
	}
	for _, tc := range []struct {
		name, config, want string
	}{
		{"legacy config", "org_id: org\n", ""},
		{"pinned config", "org_id: org\nowner_user_id: " + owner + "\n", owner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dc DeviceConfig
			if err := yaml.Unmarshal([]byte(tc.config), &dc); err != nil {
				t.Fatal(err)
			}
			if got := sessionSearchPinnedOwner(&dc); got != tc.want {
				t.Fatalf("pin = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSessionSearchPinReadAndRegistration(t *testing.T) {
	dir := t.TempDir()
	// The declared-session store refuses a group-writable node directory.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if pin, err := loadSessionSearchOwnerPin(dir, "org"); err != nil || pin != "" {
		t.Fatalf("absent pin = %q, %v", pin, err)
	}
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("org_id: other\nowner_user_id: 123e4567-e89b-42d3-a456-426614174000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSessionSearchOwnerPin(dir, "org"); err == nil {
		t.Fatal("mismatched device organization accepted")
	}
	if err := os.WriteFile(configPath, []byte("org_id: org\nowner_user_id: 123e4567-e89b-42d3-a456-426614174000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if pin, err := loadSessionSearchOwnerPin(dir, "org"); err != nil || pin != "123e4567-e89b-42d3-a456-426614174000" {
		t.Fatalf("pin = %q, %v", pin, err)
	}
	if handler := nodeSessionSearchHandler(nodeJobHandlerOpts{OrgID: "org", NodeID: "node", PermissionsDir: dir}); handler != nil {
		t.Fatal("non-Redis worker advertised session search")
	}
	if handler := nodeSessionSearchHandler(nodeJobHandlerOpts{Source: &worker.APISource{}, OrgID: "org", NodeID: "node", PermissionsDir: dir}); handler != nil {
		t.Fatal("API worker advertised session search without request-entry deletion")
	}
	handler := nodeSessionSearchHandler(nodeJobHandlerOpts{Source: &worker.RedisSource{}, OrgID: "org", NodeID: "node", PermissionsDir: dir,
		ShellEnabled:       func() bool { return true },
		ShellPasscodeState: func() (jobs.PasscodeState, error) { return jobs.PasscodeState{}, nil },
		PasscodeThrottle:   jobs.NewPasscodeThrottle(),
	})
	if handler == nil || !handler.CanHandle(worker.JobTypeSessionSearch) {
		t.Fatal("Redis worker omitted session search")
	}
	job := &worker.Job{Type: worker.JobTypeSessionSearch, Source: "redis", SourceQueue: "jobs:v1:shell:org_org:node:node", Payload: map[string]any{"requester_user_id": "123e4567-e89b-42d3-a456-426614174000", "owner_user_id": "123e4567-e89b-42d3-a456-426614174000", "query": "fixture"}}
	if err := os.WriteFile(filepath.Join(dir, "sessions.yaml"), []byte("sessions: []\nremote_search: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := handler.Execute(context.Background(), job, nil)
	if err != nil || result.Output["code"] != "disabled" {
		t.Fatalf("disabled result = %+v, %v", result, err)
	}
	// A missing sessions.yaml leaves remote search off: it is opt-in.
	if err := os.Remove(filepath.Join(dir, "sessions.yaml")); err != nil {
		t.Fatal(err)
	}
	result, err = handler.Execute(context.Background(), job, nil)
	if err != nil || result.Output["code"] != "disabled" {
		t.Fatalf("default result = %+v, %v", result, err)
	}
	// Opted in, the production wiring still applies the node passcode gate.
	// The declared-session store reads only on Linux and refuses root.
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, "sessions.yaml"), []byte("sessions: []\nremote_search: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err = handler.Execute(context.Background(), job, nil)
	if err != nil || result.Output["code"] != jobs.ReasonPasscodeNotSet {
		t.Fatalf("opted-in result without a passcode = %+v, %v", result, err)
	}
}
