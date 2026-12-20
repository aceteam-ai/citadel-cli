//go:build linux

package cmd

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func TestDenySchedulerUserRespectsAllowList(t *testing.T) {
	dir := t.TempDir()
	allow, deny := filepath.Join(dir, "allow"), filepath.Join(dir, "deny")
	if err := denySchedulerUser(allow, deny, ciRunnerAccount); err != nil {
		t.Fatal(err)
	}
	if err := denySchedulerUser(allow, deny, ciRunnerAccount); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(deny)
	if err != nil || string(data) != ciRunnerAccount+"\n" {
		t.Fatalf("deny list: %q, %v", data, err)
	}
	if err := os.WriteFile(allow, []byte("other-user\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := denySchedulerUser(allow, deny, ciRunnerAccount); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allow, []byte(ciRunnerAccount+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := denySchedulerUser(allow, deny, ciRunnerAccount); err == nil {
		t.Fatal("scheduler allow list admitted the CI account")
	}
}

func TestClearCIScheduledJobsRemovesCronAndAt(t *testing.T) {
	ci := &user.User{Username: ciRunnerAccount}
	var calls []string
	atqCalls := 0
	commands := ciScheduleCommands{
		available: func(name string) bool { return name == "crontab" || name == "atq" || name == "atrm" },
		run: func(_ context.Context, asUser bool, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			switch name {
			case "crontab":
				if asUser {
					t.Fatal("crontab must run as root for the named account")
				}
				return []byte("* * * * * old-job\n"), nil
			case "atq":
				if !asUser {
					t.Fatal("atq must list only the CI account's jobs")
				}
				atqCalls++
				if atqCalls == 1 {
					return []byte("42\tSat Dec 20 12:00:00 2026 a citadel-ci\n"), nil
				}
				return nil, nil
			case "atrm":
				if asUser {
					t.Fatal("atrm must run as root")
				}
				return nil, nil
			}
			return nil, errors.New("unexpected command")
		},
	}
	if err := clearCIScheduledJobs(context.Background(), ci, commands); err != nil {
		t.Fatal(err)
	}
	want := []string{"crontab -u citadel-ci -l", "crontab -u citadel-ci -r", "atq ", "atrm 42", "atq "}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Fatalf("scheduler cleanup calls: %v", calls)
	}
}
