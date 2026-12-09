// internal/services/external_supervisor.go
package services

import (
	"fmt"
	"strings"
)

// This is the "is a native engine's live process owned by an external
// supervisor" decision, split into a pure core (classifyExternalSupervisor)
// that takes the two cgroup file contents as strings and a platform wrapper
// (externalSupervisorUnit, external_supervisor_{linux,other}.go) that reads
// /proc. The split keeps the parsing testable with fabricated /proc content --
// a test must never read /proc of a real pid, and this dev box runs a live node.
//
// Why it exists: the stock ollama install runs as a host systemd service
// (User=ollama, Restart=always). citadel did not start it, cannot signal it
// (wrong user -> EPERM) and cannot make a kill stick (relaunched in seconds), so
// a stop that signals it is a doomed no-op that still reports success. Detecting
// the external supervisor lets stop report guidance instead (see #1084 for the
// docker analogue: an adopted external engine is a clear no-op, not a failure).

// classifyExternalSupervisor reports whether the target process's cgroup places
// it under a systemd *.service unit that is NOT this process's own unit.
//
// The self-comparison is load-bearing: a native engine that CITADEL started is a
// child of the citadel worker and inherits its cgroup, so from inside a
// systemd-run `citadel work` (self == citadel's own unit) the engine's unit
// equals self's unit and is correctly NOT external. Only a DIFFERENT *.service
// counts. A process owned by a *.scope (a login/transient session, i.e. a
// hand-run binary) or by no unit at all is never external -- scopes are not
// restart-supervised, so citadel can stop such a process itself.
//
// systemOwned reports whether the unit is a HOST system-manager unit, i.e. the
// cgroup path has exactly the shape /system.slice/<unit> (optionally with
// delegated non-unit sub-cgroups beneath the unit). Anything else is refused:
// a per-user manager unit (user.slice/.../user@<uid>.service/...), or a unit of
// a NESTED systemd (an LXC/incus guest under /lxc.payload.<c>/system.slice/, an
// nspawn machine under /machine.slice/systemd-nspawn@<c>.service/payload/, a
// systemd-in-docker container under /system.slice/docker-<id>.scope/...) whose
// unit name merely collides with a host unit. Reservation attribution only
// accepts system-owned units (see externalServiceProcesses); the stop-guidance
// path keeps naming such a unit.
func classifyExternalSupervisor(targetCgroup, selfCgroup string) (unit string, external bool, systemOwned bool) {
	path := systemdCgroupPath(targetCgroup)
	targetUnit := systemdUnitFromCgroup(targetCgroup)
	if targetUnit == "" {
		return "", false, false
	}
	if targetUnit == systemdUnitFromCgroup(selfCgroup) {
		return "", false, false
	}
	return targetUnit, true, systemManagerOwned(path, targetUnit)
}

// systemManagerOwned reports whether the owning unit is a unit of the HOST
// system manager. It is an allowlist of one shape: the path must be exactly
// /system.slice/<unit>, optionally followed by delegated sub-cgroups that are
// not themselves systemd units or slices. Any other segment above the unit
// (user.slice, user@<uid>.service, machine.slice, lxc.payload.<c>, a .scope or
// .service of a container) means the unit belongs to a per-user or nested
// systemd manager. citadel cannot manage such a unit with plain
// `systemctl stop <unit>`, and its unit name may collide with a host unit, so
// VRAM must never be attributed to it. Because the accepted shape pins the full
// path, the unit name alone then identifies a single host cgroup.
//
// Template instances (/system.slice/system-<t>.slice/<t>@<i>.service) are
// deliberately not accepted; failing closed only costs attribution.
func systemManagerOwned(path, unit string) bool {
	if path == "" || unit == "" {
		return false
	}
	if !strings.HasPrefix(path, "/") {
		return false
	}
	segments := strings.Split(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/"), "/")
	if len(segments) < 2 || segments[0] != "system.slice" || segments[1] != unit {
		return false
	}
	for _, seg := range segments[2:] {
		if seg == "" || isSystemdUnitSegment(seg) {
			return false
		}
	}
	return true
}

// isSystemdUnitSegment reports whether a cgroup path segment names a systemd
// unit or slice. Below an accepted /system.slice/<unit>, such a segment means a
// nested manager runs inside the unit's delegated subtree.
func isSystemdUnitSegment(seg string) bool {
	return strings.HasSuffix(seg, ".service") ||
		strings.HasSuffix(seg, ".scope") ||
		strings.HasSuffix(seg, ".slice")
}

// systemdUnitFromCgroup returns the owning systemd *.service unit for a process
// given its /proc/<pid>/cgroup contents, or "" when the leaf-most owning cgroup
// is a *.scope (a session/transient scope, not a restart-supervised service) or
// there is no unit at all.
func systemdUnitFromCgroup(content string) string {
	path := systemdCgroupPath(content)
	if path == "" {
		return ""
	}
	if unit, isService := leafOwningUnit(path); isService {
		return unit
	}
	return ""
}

// systemdCgroupPath extracts the cgroup path systemd owns. cgroup v2 has a
// single "0::<path>" line (empty controllers); cgroup v1 has one line per
// controller and the authoritative one is the "name=systemd" hierarchy. Either
// form's line is "hierarchy-ID:controllers:path".
func systemdCgroupPath(content string) string {
	var fallback string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		controllers, path := parts[1], parts[2]
		if controllers == "" || strings.Contains(controllers, "name=systemd") {
			return path
		}
		if fallback == "" {
			fallback = path
		}
	}
	return fallback
}

// leafOwningUnit walks a cgroup path from the leaf toward the root and returns
// the first segment that is a systemd unit: a *.service (isService true) or a
// *.scope (isService false). Walking from the leaf -- not "the deepest .service
// anywhere" -- is what keeps a hand-run process under a graphical terminal
// (.../user@1000.service/app.slice/vte-spawn-x.scope) classified by its OWNING
// scope, not misattributed to the user@<uid>.service manager higher up the tree.
// A delegated sub-cgroup (.../ollama.service/subcg) still resolves to its
// service by walking up past the non-unit leaf.
func leafOwningUnit(path string) (unit string, isService bool) {
	segments := strings.Split(path, "/")
	for i := len(segments) - 1; i >= 0; i-- {
		seg := segments[i]
		if strings.HasSuffix(seg, ".service") {
			return seg, true
		}
		if strings.HasSuffix(seg, ".scope") {
			return seg, false
		}
	}
	return "", false
}

// ExternallyManagedGuidance is the operator-facing message for a native engine
// that a host systemd unit owns. Both stop call sites (the SERVICE_STOP job and
// the `citadel stop` CLI) use it so the wording cannot drift. citadel
// deliberately does NOT attempt `sudo systemctl stop` unattended: it did not
// install the unit, has no sudo, and stopping it could disrupt dependents.
func ExternallyManagedGuidance(serviceName, unit string) string {
	if strings.TrimSpace(unit) == "" {
		return fmt.Sprintf(
			"%s is managed outside citadel by host systemd units; citadel will not stop it.\n"+
				"  More than one unit owns matching processes, so name the serving unit explicitly with sudo systemctl stop <unit>.",
			serviceName)
	}
	ctl := strings.TrimSuffix(unit, ".service")
	return fmt.Sprintf(
		"%s is managed outside citadel by host systemd unit %s; citadel will not stop it.\n"+
			"  To stop it: sudo systemctl stop %s   (add: sudo systemctl disable %s to keep it down)",
		serviceName, unit, ctl, ctl)
}
