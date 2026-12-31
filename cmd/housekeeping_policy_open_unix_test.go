//go:build linux || darwin

package cmd

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestHousekeepingPolicyRefusesWritableByOthers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	policy := `{"version":1,"targets":[{"id":"cache-a","kind":"scratch","root":"` + t.TempDir() + `"}]}`
	if err := os.WriteFile(path, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readHousekeepingPolicyFile(path); err != nil {
		t.Fatalf("private policy refused: %v", err)
	}
	if got := housekeepingDoctorFromPolicy(path); got == nil || got.State != "declared" {
		t.Fatalf("private policy doctor = %+v", got)
	}
	for _, mode := range []os.FileMode{0620, 0602, 0666} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := readHousekeepingPolicyFile(path); err == nil {
			t.Fatalf("policy mode %o was read", mode)
		}
		if got := housekeepingDoctorFromPolicy(path); got == nil || got.State != "unavailable" {
			t.Fatalf("policy mode %o doctor = %+v", mode, got)
		}
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readHousekeepingPolicyFile(path); err != nil {
		t.Fatalf("read-only shared policy refused: %v", err)
	}
}

func TestHousekeepingPolicyTrustedRequiresOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !housekeepingPolicyTrusted(info) {
		t.Fatal("own private policy not trusted")
	}
	stat := *info.Sys().(*syscall.Stat_t)
	stat.Uid = uint32(os.Geteuid()) + 1
	if housekeepingPolicyTrusted(foreignOwnerInfo{FileInfo: info, sys: &stat}) {
		t.Fatal("policy owned by another user trusted")
	}
}

type foreignOwnerInfo struct {
	os.FileInfo
	sys *syscall.Stat_t
}

func (f foreignOwnerInfo) Sys() any { return f.sys }

func TestHousekeepingPolicyOpenRefusesLinkAndDoesNotBlockOnPipe(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(target, []byte(`{"version":1,"targets":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if file, err := openHousekeepingPolicy(link); err == nil {
		_ = file.Close()
		t.Fatal("followed a policy symlink")
	}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	type result struct {
		mode os.FileMode
		err  error
	}
	done := make(chan result, 1)
	go func() {
		file, err := openHousekeepingPolicy(pipe)
		if err != nil {
			done <- result{err: err}
			return
		}
		info, statErr := file.Stat()
		closeErr := file.Close()
		if statErr != nil {
			done <- result{err: statErr}
		} else if closeErr != nil {
			done <- result{err: closeErr}
		} else {
			done <- result{mode: info.Mode()}
		}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.mode&os.ModeNamedPipe == 0 {
			t.Fatalf("policy pipe was not identified: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("policy pipe open blocked")
	}
}
