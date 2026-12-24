package controlcenter

import (
	"reflect"
	"strings"
	"testing"
)

// TestServiceCommandArgv pins #1501: on Linux the Control Center install
// always asks for the system unit, and a root TUI does not wrap it in sudo.
func TestServiceCommandArgv(t *testing.T) {
	cases := []struct {
		name   string
		goos   string
		verb   string
		isRoot bool
		want   []string
	}{
		{"linux root install", "linux", "install", true, []string{"/bin/citadel", "service", "install", "--system"}},
		{"linux user install", "linux", "install", false, []string{"sudo", "/bin/citadel", "service", "install", "--system"}},
		{"linux root uninstall", "linux", "uninstall", true, []string{"/bin/citadel", "service", "uninstall"}},
		{"linux user uninstall", "linux", "uninstall", false, []string{"sudo", "/bin/citadel", "service", "uninstall"}},
		{"darwin install", "darwin", "install", false, []string{"/bin/citadel", "service", "install"}},
		{"windows install", "windows", "install", true, []string{"/bin/citadel", "service", "install"}},
		{"unsupported", "plan9", "install", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := serviceCommandArgv(tc.goos, "/bin/citadel", tc.verb, tc.isRoot)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCommandFailureLinesKeepsTheCause reproduces the #1501 log: the first
// line was a success message and the systemctl error came after it.
func TestCommandFailureLinesKeepsTheCause(t *testing.T) {
	out := []byte("Created unit file: /root/.config/systemd/user/citadel.service\n" +
		"Failed to connect to user scope bus via local transport\n" +
		"Error: systemctl --user daemon-reload: exit status 1\n\n")
	got := commandFailureLines(out)
	if len(got) != 3 {
		t.Fatalf("got %d lines, want 3: %q", len(got), got)
	}
	if !strings.Contains(got[len(got)-1], "daemon-reload") {
		t.Fatalf("last line should carry the cause, got %q", got)
	}
}

func TestCommandFailureLinesKeepsTheTail(t *testing.T) {
	var b strings.Builder
	for i := 0; i < maxFailureLines+5; i++ {
		b.WriteString("progress\n")
	}
	b.WriteString("the real error\n")
	got := commandFailureLines([]byte(b.String()))
	if len(got) != maxFailureLines {
		t.Fatalf("got %d lines, want %d", len(got), maxFailureLines)
	}
	if got[len(got)-1] != "the real error" {
		t.Fatalf("tail lost: %q", got[len(got)-1])
	}
	if commandFailureLines(nil) != nil {
		t.Fatal("empty output should yield no lines")
	}
}
