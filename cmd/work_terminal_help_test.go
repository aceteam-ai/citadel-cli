package cmd

import (
	"net"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/terminal"
)

func TestWorkTerminalHostHelpMatchesDefault(t *testing.T) {
	t.Setenv("CITADEL_TERMINAL_HOST", "")
	host := terminal.DefaultConfig().Host
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Fatalf("terminal default host %q must be loopback", host)
	}
	flag := workCmd.Flags().Lookup("terminal-host")
	if flag == nil {
		t.Fatal("missing terminal-host flag")
	}
	if flag.DefValue != "" {
		t.Fatal("terminal-host must retain its empty default so environment configuration can apply")
	}
	for _, want := range []string{"default: " + host, "CITADEL_TERMINAL_HOST"} {
		if !strings.Contains(flag.Usage, want) {
			t.Errorf("terminal-host help %q must include %q", flag.Usage, want)
		}
		if !strings.Contains(workCmd.Flags().FlagUsages(), want) {
			t.Errorf("rendered work help must include %q", want)
		}
	}
}
