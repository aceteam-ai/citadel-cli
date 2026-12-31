//go:build linux

package laneinventory

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// A console VT is in the map under its own name. The pinned process reader
// never listed console VTs, so console panes always reported unavailable.
func TestLinuxTerminalsIncludesConsole(t *testing.T) {
	var st unix.Stat_t
	if unix.Lstat("/dev/tty1", &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR {
		t.Skip("no console VT device on this host")
	}
	terms, err := linuxTerminals("/dev")
	if err != nil {
		t.Fatal(err)
	}
	key := ttyDevice{major: unix.Major(uint64(st.Rdev)), minor: unix.Minor(uint64(st.Rdev))}
	if terms[key] != "/dev/tty1" {
		t.Fatalf("console tty1 missing from map: %q", terms[key])
	}
}

func TestLinuxTerminalsRefusesUnreadableDir(t *testing.T) {
	if _, err := linuxTerminals(t.TempDir() + "/absent"); err == nil {
		t.Fatal("missing device dir must refuse")
	}
}

// A real child on a fresh pseudo terminal resolves to that terminal's name,
// through /proc/<pid>/stat and the once-per-collection map.
func TestNativeTerminalLookupResolvesChildPTY(t *testing.T) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skip("no pseudo terminal support")
	}
	defer master.Close()
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Skip("cannot unlock pseudo terminal")
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Skip("cannot read pseudo terminal number")
	}
	name := "/dev/pts/" + strconv.Itoa(n)
	slave, err := os.OpenFile(name, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skip("cannot open pseudo terminal")
	}
	defer slave.Close()
	cmd := exec.Command("sleep", "30")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Skip("cannot start child on pseudo terminal")
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	lookup, err := nativeTerminalLookup("/proc", "/dev")
	if err != nil || lookup == nil {
		t.Fatal("lookup unavailable", err)
	}
	got, err := lookup(int32(cmd.Process.Pid))(context.Background())
	if err != nil || got != name {
		t.Fatalf("child terminal = %q (%v), want %q", got, err, name)
	}
	if !paneTTY.MatchString(got) {
		t.Fatal("resolved name is not a pane TTY")
	}
	// The test process itself may or may not have a terminal; a PID that is
	// gone must refuse rather than report a terminal.
	if _, err := lookup(-1)(context.Background()); err == nil {
		t.Fatal("absent process must refuse")
	}
}
