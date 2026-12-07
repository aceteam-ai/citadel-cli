package catalog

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
// module's own current container, as reported by the engine.
func withoutOwnPorts(conflicts []PortSpec, module, servicesDir string) []PortSpec {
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
			}
		}
		if !held || foreign {
			kept = append(kept, spec)
		}
	}
	return kept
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
