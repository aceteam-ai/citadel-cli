package cmd

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

func TestPermissionExpiryCLI(t *testing.T) {
	for _, surface := range []string{"browser", "desktop", "console", "files", "shell", "container_host"} {
		t.Run(surface, func(t *testing.T) {
			dir := t.TempDir()
			deadline := time.Now().Add(2 * time.Minute).UTC().Truncate(time.Second)
			run := func(args ...string) error {
				cmd := newTimedPermissionCommand(surface, func() string { return dir })
				cmd.SetArgs(args)
				return cmd.Execute()
			}
			if err := run("on", "--expires-at", deadline.Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
			if !config.LoadPermissions(dir).ExpiresAt[surface].Equal(deadline) {
				t.Fatal("CLI deadline missing")
			}
			if err := run("on", "--expires-at", "tomorrow"); err == nil {
				t.Fatal("malformed expiry accepted")
			}
			if err := run("off", "--expires-at", "tomorrow"); err != nil {
				t.Fatal(err)
			}
			if len(config.LoadPermissions(dir).ExpiresAt) != 0 {
				t.Fatal("CLI disable kept deadline")
			}
			if err := run("enable", "--expires-at", deadline.Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
			if err := run("enable"); err != nil {
				t.Fatal(err)
			}
			if len(config.LoadPermissions(dir).ExpiresAt) != 0 {
				t.Fatal("permanent re-enable kept deadline")
			}
		})
	}
}

func TestPermissionsHeartbeatIncludesExpiry(t *testing.T) {
	p := config.DefaultPermissions()
	deadline := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if err := p.SetSurface("shell", true, &deadline); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(permissionsToHeartbeat(p))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"expires_at":{"shell":"`+deadline.Format(time.RFC3339)+`"}`) {
		t.Fatalf("missing expiry in node payload: %s", data)
	}
}

func TestPermissionExpiryStartupMonitorRevertsOfflineGrant(t *testing.T) {
	dir := t.TempDir()
	p := config.DefaultPermissions()
	past := time.Now().Add(-time.Minute)
	if err := p.SetSurface("shell", true, &past); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	stop := startPermissionExpiryMonitor(t.Context(), dir)
	defer stop()
	if got := config.LoadPermissions(dir); got.Shell || len(got.ExpiresAt) != 0 {
		t.Fatal("startup did not persist expired grant before returning")
	}
}
