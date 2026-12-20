//go:build linux

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// denyCIScheduledJobs prevents the job account from registering work that
// survives a process and home reset. Existing allow lists take precedence;
// refuse provisioning if one explicitly admits the job account.
func denyCIScheduledJobs() error {
	for _, paths := range [][2]string{{"/etc/cron.allow", "/etc/cron.deny"}, {"/etc/at.allow", "/etc/at.deny"}} {
		if err := denySchedulerUser(paths[0], paths[1], ciRunnerAccount); err != nil {
			return err
		}
	}
	return nil
}

func denySchedulerUser(allow, deny, account string) error {
	if data, err := os.ReadFile(allow); err == nil {
		if schedulerListHasUser(data, account) {
			return fmt.Errorf("scheduler allow list %s admits CI job account", allow)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := os.ReadFile(deny)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if schedulerListHasUser(data, account) {
		return nil
	}
	if fi, err := os.Lstat(deny); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("scheduler deny list %s is not a regular file", deny)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(deny, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	line := account + "\n"
	if len(data) > 0 && data[len(data)-1] != '\n' {
		line = "\n" + line
	}
	_, writeErr := f.WriteString(line)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func schedulerListHasUser(data []byte, account string) bool {
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == account {
			return true
		}
	}
	return false
}

type ciScheduleCommands struct {
	available func(string) bool
	run       func(context.Context, bool, string, ...string) ([]byte, error)
}

func liveCIScheduleCommands(ci *user.User) ciScheduleCommands {
	uid, _ := strconv.ParseUint(ci.Uid, 10, 32) // resetCIAccount already validates both ids.
	gid, _ := strconv.ParseUint(ci.Gid, 10, 32)
	return ciScheduleCommands{
		available: func(name string) bool {
			if _, err := exec.LookPath(name); err == nil {
				return true
			}
			// Service PATH may omit sbin, where the daemon is installed.
			if name == "cron" || name == "crond" || name == "atd" {
				_, err := os.Stat("/usr/sbin/" + name)
				return err == nil
			}
			return false
		},
		run: func(ctx context.Context, asUser bool, name string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.WaitDelay = 2 * time.Second // Bound inherited pipe waits.
			cmd.Env = append(os.Environ(), "LC_ALL=C", "HOME="+ci.HomeDir)
			if asUser {
				cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
					Uid: uint32(uid), Gid: uint32(gid), NoSetGroups: true,
				}}
			}
			return cmd.CombinedOutput()
		},
	}
}

// clearCIScheduledJobs runs after the account processes are killed and before
// its writable state is recreated. An absent scheduler tool is acceptable
// only when its daemon is also absent; any cleanup error fails the reset.
func clearCIScheduledJobs(ctx context.Context, ci *user.User, commands ciScheduleCommands) error {
	if commands.available("crontab") {
		out, err := commands.run(ctx, false, "crontab", "-u", ci.Username, "-l")
		if err == nil {
			if out, err = commands.run(ctx, false, "crontab", "-u", ci.Username, "-r"); err != nil {
				return fmt.Errorf("remove CI crontab: %w: %s", err, strings.TrimSpace(string(out)))
			}
		} else if !strings.Contains(string(out), "no crontab for "+ci.Username) {
			return fmt.Errorf("inspect CI crontab: %w: %s", err, strings.TrimSpace(string(out)))
		}
	} else if commands.available("cron") || commands.available("crond") {
		return errors.New("cron daemon is present but crontab cleanup tool is missing")
	}
	if !commands.available("atq") && !commands.available("atrm") {
		if commands.available("atd") {
			return errors.New("at daemon is present but at cleanup tools are missing")
		}
		return nil
	}
	if !commands.available("atq") || !commands.available("atrm") {
		return errors.New("at cleanup requires both atq and atrm")
	}
	out, err := commands.run(ctx, true, "atq")
	if err != nil {
		return fmt.Errorf("list CI at jobs: %w: %s", err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		id, parseErr := strconv.ParseUint(fields[0], 10, 64)
		if parseErr != nil || id == 0 {
			return fmt.Errorf("invalid CI at job id in %q", line)
		}
		if out, err := commands.run(ctx, false, "atrm", strconv.FormatUint(id, 10)); err != nil {
			return fmt.Errorf("remove CI at job: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	out, err = commands.run(ctx, true, "atq")
	if err != nil {
		return fmt.Errorf("CI at jobs remain after cleanup: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if strings.TrimSpace(string(out)) != "" {
		return fmt.Errorf("CI at jobs remain after cleanup: %s", strings.TrimSpace(string(out)))
	}
	return nil
}
