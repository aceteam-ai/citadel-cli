// internal/services/external_supervisor_test.go
package services

import (
	"strings"
	"testing"
)

// TestClassifyExternalSupervisor drives the pure decision core with fabricated
// /proc/<pid>/cgroup contents -- never a real /proc read, since this dev box
// runs a live node whose real ollama.service would otherwise be in scope.
func TestClassifyExternalSupervisor(t *testing.T) {
	// cgroup v1 has one line per controller; the "name=systemd" line is
	// authoritative. Pin that the multi-line form resolves the same unit.
	v1Ollama := "12:pids:/system.slice/ollama.service\n" +
		"11:memory:/system.slice/ollama.service\n" +
		"1:name=systemd:/system.slice/ollama.service\n"
	v1Citadel := "1:name=systemd:/system.slice/citadel-worker.service\n"

	cases := []struct {
		name            string
		target          string
		self            string
		wantUnit        string
		wantExternal    bool
		wantSystemOwned bool
	}{
		{
			name:         "citadel-started engine shares citadel's own unit",
			target:       "0::/system.slice/citadel-worker.service",
			self:         "0::/system.slice/citadel-worker.service",
			wantExternal: false,
		},
		{
			name:            "host ollama.service seen from inside citadel-worker",
			target:          "0::/system.slice/ollama.service",
			self:            "0::/system.slice/citadel-worker.service",
			wantUnit:        "ollama.service",
			wantExternal:    true,
			wantSystemOwned: true,
		},
		{
			name:            "host ollama.service seen from a login shell scope",
			target:          "0::/system.slice/ollama.service",
			self:            "0::/user.slice/user-1000.slice/session-3.scope",
			wantUnit:        "ollama.service",
			wantExternal:    true,
			wantSystemOwned: true,
		},
		{
			// Leaf owner is a .scope even though user@1000.service is higher up
			// the tree. A hand-run binary from a graphical terminal must NOT be
			// misattributed to the user manager (would say "stop user@1000").
			name:         "hand-run process under a graphical terminal scope",
			target:       "0::/user.slice/user-1000.slice/user@1000.service/app.slice/vte-spawn-abc.scope",
			self:         "0::/system.slice/citadel-worker.service",
			wantExternal: false,
		},
		{
			// The leaf unit IS ollama.service, but the path runs through
			// user.slice/user@1000.service: the unit lives in the per-user
			// systemd manager, so reservation attribution must refuse it
			// even though the name looks system-manageable.
			name:            "ollama.service under the user manager is not system-owned",
			target:          "0::/user.slice/user-1000.slice/user@1000.service/app.slice/ollama.service",
			self:            "0::/system.slice/citadel-worker.service",
			wantUnit:        "ollama.service",
			wantExternal:    true,
			wantSystemOwned: false,
		},
		{
			name:            "delegated sub-cgroup resolves up to its service",
			target:          "0::/system.slice/ollama.service/subcg",
			self:            "0::/system.slice/citadel-worker.service",
			wantUnit:        "ollama.service",
			wantExternal:    true,
			wantSystemOwned: true,
		},
		{
			// An LXC/incus guest runs its own systemd; its ollama.service only
			// shares the NAME of a host unit. Not a host system-manager unit.
			name:            "lxc guest ollama.service is not system-owned",
			target:          "0::/lxc.payload.guest1/system.slice/ollama.service",
			self:            "0::/system.slice/citadel-worker.service",
			wantUnit:        "ollama.service",
			wantExternal:    true,
			wantSystemOwned: false,
		},
		{
			name:            "nspawn machine ollama.service is not system-owned",
			target:          "0::/machine.slice/systemd-nspawn@guest1.service/payload/system.slice/ollama.service",
			self:            "0::/system.slice/citadel-worker.service",
			wantUnit:        "ollama.service",
			wantExternal:    true,
			wantSystemOwned: false,
		},
		{
			name:            "systemd-in-docker ollama.service is not system-owned",
			target:          "0::/system.slice/docker-0123abcd.scope/system.slice/ollama.service",
			self:            "0::/system.slice/citadel-worker.service",
			wantUnit:        "ollama.service",
			wantExternal:    true,
			wantSystemOwned: false,
		},
		{
			name:            "cgroup v1 multi-line resolves the systemd hierarchy",
			target:          v1Ollama,
			self:            v1Citadel,
			wantUnit:        "ollama.service",
			wantExternal:    true,
			wantSystemOwned: true,
		},
		{
			name:         "root cgroup with no owning unit",
			target:       "0::/",
			self:         "0::/system.slice/citadel-worker.service",
			wantExternal: false,
		},
		{
			// Same unit AND both are a bare scope: a citadel run from a shell that
			// itself started a child engine in the same session scope.
			name:         "both in the same session scope",
			target:       "0::/user.slice/user-1000.slice/session-3.scope",
			self:         "0::/user.slice/user-1000.slice/session-3.scope",
			wantExternal: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unit, external, systemOwned := classifyExternalSupervisor(tc.target, tc.self)
			if external != tc.wantExternal {
				t.Errorf("external = %v, want %v (unit=%q)", external, tc.wantExternal, unit)
			}
			if unit != tc.wantUnit {
				t.Errorf("unit = %q, want %q", unit, tc.wantUnit)
			}
			if external && systemOwned != tc.wantSystemOwned {
				t.Errorf("systemOwned = %v, want %v (unit=%q)", systemOwned, tc.wantSystemOwned, unit)
			}
		})
	}
}

// TestSystemManagerOwned drives the pure attribution predicate directly with
// fabricated cgroup paths -- no /proc reads. Only the host shape
// /system.slice/<unit> (plus delegated non-unit sub-cgroups) is accepted; any
// per-user or nested-manager prefix disqualifies the unit.
func TestSystemManagerOwned(t *testing.T) {
	cases := []struct {
		name string
		path string
		unit string
		want bool
	}{
		{name: "host unit", path: "/system.slice/ollama.service", unit: "ollama.service", want: true},
		{name: "host unit delegated sub-cgroup", path: "/system.slice/ollama.service/subcg", unit: "ollama.service", want: true},
		{name: "host unit nested sub-cgroups", path: "/system.slice/ollama.service/a/b", unit: "ollama.service", want: true},
		{name: "user manager app slice", path: "/user.slice/user-1000.slice/user@1000.service/app.slice/ollama.service", unit: "ollama.service", want: false},
		{name: "user manager", path: "/user.slice/user-1000.slice/user@1000.service/ollama.service", unit: "ollama.service", want: false},
		{name: "user slice without manager", path: "/user.slice/user-1000.slice/ollama.service", unit: "ollama.service", want: false},
		{name: "lxc payload guest", path: "/lxc.payload.guest1/system.slice/ollama.service", unit: "ollama.service", want: false},
		{name: "lxc payload guest sub-cgroup", path: "/lxc.payload.guest1/system.slice/ollama.service/subcg", unit: "ollama.service", want: false},
		{name: "nspawn machine guest", path: "/machine.slice/systemd-nspawn@guest1.service/payload/system.slice/ollama.service", unit: "ollama.service", want: false},
		{name: "systemd in docker", path: "/system.slice/docker-0123abcd.scope/system.slice/ollama.service", unit: "ollama.service", want: false},
		{name: "unit under another host service", path: "/system.slice/lxc.service/payload/ollama.service", unit: "ollama.service", want: false},
		{name: "unit under a nested slice", path: "/system.slice/system-ollama.slice/ollama.service", unit: "ollama.service", want: false},
		{name: "unit name mismatch", path: "/system.slice/other.service", unit: "ollama.service", want: false},
		{name: "nested manager inside a host unit", path: "/system.slice/ollama.service/payload/system.slice", unit: "ollama.service", want: false},
		{name: "relative path", path: "system.slice/ollama.service", unit: "ollama.service", want: false},
		{name: "empty path", path: "", unit: "ollama.service", want: false},
		{name: "empty unit", path: "/system.slice/ollama.service", unit: "", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := systemManagerOwned(tc.path, tc.unit); got != tc.want {
				t.Errorf("systemManagerOwned(%q, %q) = %v, want %v", tc.path, tc.unit, got, tc.want)
			}
		})
	}
}

func TestExternallyManagedGuidance(t *testing.T) {
	msg := ExternallyManagedGuidance("ollama", "ollama.service")
	for _, want := range []string{
		"ollama is managed outside citadel by host systemd unit ollama.service",
		"sudo systemctl stop ollama",
		"sudo systemctl disable ollama",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("guidance missing %q\n got: %s", want, msg)
		}
	}
	// The command form strips the .service suffix; the identifying phrase keeps
	// the full unit name. Guard against a doubled ".service.service".
	if strings.Contains(msg, "systemctl stop ollama.service") {
		t.Errorf("command form should use the bare unit name, got: %s", msg)
	}
}
