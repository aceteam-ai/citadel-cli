package catalog

import (
	"net/netip"
	"strings"
)

// Own-container exclusion for update-in-place (aceteam-ai/citadel-cli#2335).
//
// `module update` and its rollback re-install a module while its current
// container may still be running, so the pre-start host-port and container-name
// checks would see that container holding its own ports and name and refuse the
// update. Stopping the module first (as MODULE_SET does) would take a healthy
// module down just to run a check that can still refuse, and a failed update
// would leave it down. Instead the check excludes what the module itself holds.
//
// Ownership is the same evidence findPortOwners already uses for the "managed"
// verdict, read from the container engine: the container's compose project
// label must be exactly citadel's project for this node, and its name must be
// the one citadel gives THIS module's installed compose (managedServiceFor).
// The module must also be in the node manifest. A name prefix alone never
// qualifies, and a port is excluded only when every container publishing it on
// that protocol is the module's own: a port a foreign container also holds, or
// that the engine does not report at all (a host process), still conflicts.

// containerNameConflictFn is the container-name seam; tests replace it so the
// check runs without a live engine.
var containerNameConflictFn = ContainerNameConflict

// containerInventoryFn lists every container, running or not, with its labels.
// Tests replace it so ownership is exercised without a live engine.
var containerInventoryFn = func() []containerPublication { return listContainers(true) }

// withoutOwnPorts drops from conflicts each spec that is held only by the named
// module's own current container, as reported by the engine. wantHosts maps a
// spec to the host addresses the incoming compose binds it on (see
// ComposePublishedHosts); a spec it does not list is wanted on every interface.
//
// A spec is dropped only when every container publishing it is the module's own
// AND each address the engine reports for that publication overlaps an address
// the incoming compose binds. A publication on an address the update will not
// bind is not provably the holder of what this check saw, so it still conflicts.
// Where the engine reports no address the publication counts as overlapping.
func withoutOwnPorts(conflicts []PortSpec, module, servicesDir string, wantHosts map[PortSpec][]string) []PortSpec {
	if len(conflicts) == 0 {
		return conflicts
	}
	owners := findPortOwnersFor(conflicts, servicesDir)
	var kept []PortSpec
	for _, spec := range conflicts {
		spec = normalizePortSpec(spec)
		held, foreign := false, false
		for _, owner := range owners {
			if !ownerHolds(owner, spec) {
				continue
			}
			held = true
			if !owner.Managed || owner.Service != module {
				foreign = true
				continue
			}
			if !hostsOverlap(wantHosts[spec], owner.Hosts[spec]) {
				foreign = true
			}
		}
		if !held || foreign {
			kept = append(kept, spec)
		}
	}
	return kept
}

// hostsOverlap reports whether every address in have overlaps some address in
// want. No addresses on either side means "unknown or every interface", which
// overlaps anything; a wildcard address (0.0.0.0, ::, *) overlaps anything.
func hostsOverlap(want, have []string) bool {
	if len(want) == 0 || len(have) == 0 {
		return true
	}
	for _, h := range have {
		ok := false
		for _, w := range want {
			if hostAddrsOverlap(w, h) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// hostAddrsOverlap reports whether the compose-bound address a and the
// engine-reported address b can be the same bind.
func hostAddrsOverlap(a, b string) bool {
	if isWildcardHost(a) || isWildcardHost(b) {
		return true
	}
	pa, errA := netip.ParseAddr(a)
	pb, errB := netip.ParseAddr(b)
	// a is the address the incoming compose binds. When it is not a literal IP
	// (an unresolved ${VAR:-default} or any other text) it cannot be compared:
	// it is unknown, which overlaps, never a mismatch.
	if errA != nil {
		return true
	}
	if errB != nil {
		return strings.EqualFold(a, b)
	}
	return pa.Unmap() == pb.Unmap()
}

func isWildcardHost(h string) bool {
	h = strings.TrimSpace(h)
	if h == "" || h == "*" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.IsUnspecified()
}

func ownerHolds(owner PortOwner, spec PortSpec) bool {
	for _, held := range owner.Specs {
		if normalizePortSpec(held) == spec {
			return true
		}
	}
	return false
}

// ownContainerNamed reports whether the container called containerName is the
// named module's own, by the same project-and-name evidence as above.
func ownContainerNamed(containerName, module, servicesDir string) bool {
	project := citadelProject(servicesDir)
	services := readManifestServices(servicesDir)
	for _, pub := range containerInventoryFn() {
		if pub.Name != containerName {
			continue
		}
		if svc, ok := managedServiceFor(pub, services, project); ok && svc == module {
			return true
		}
	}
	return false
}

// ModuleContainerNames lists the engine's containers (running or not) that are
// the named module's own, by the same project-and-name evidence ownContainerNamed
// uses: this is how a caller learns the module's real container name from its
// installed compose rather than assuming citadel-<module>. It also includes the
// name the installed compose pins (or the citadel-<module> default), so the
// answer is still usable when the engine inventory is unavailable. Names are
// returned only if they are valid container names.
func ModuleContainerNames(module, servicesDir string) []string {
	project := citadelProject(servicesDir)
	services := readManifestServices(servicesDir)
	var names []string
	seen := map[string]bool{}
	add := func(n string) {
		if validContainerName(n) && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	found := false
	for _, svc := range services {
		if svc.Name != module {
			continue
		}
		found = true
		if svc.Container != "" {
			add(svc.Container)
		} else {
			add("citadel-" + svc.Name)
		}
	}
	if !found {
		add("citadel-" + module)
	}
	// The pinned or default name above is added without label evidence (the same
	// exposure as assuming citadel-<module>); only the engine-listed names below
	// are backed by the project label and name match.
	for _, pub := range containerInventoryFn() {
		if svc, ok := managedServiceFor(pub, services, project); ok && svc == module {
			add(pub.Name)
		}
	}
	return names
}
