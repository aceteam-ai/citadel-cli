package compose

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/composerefresh"
	"github.com/aceteam-ai/citadel-cli/services"
)

// ReconcileCPUComposeOnDisk changes only the GPU flavor of a known embedded
// template. Operator edits and same-flavor historical templates are preserved;
// ordinary template upgrades remain the versioned refresh sweep's job. The
// local CLI callers hold the mutation lock; worker calls use their serialized
// job lane. The replacement rechecks bytes but is not an interprocess lock.
// This does not restart a service.
//
// The logger must be supplied by every start-path caller (aceteam-ai/citadel-cli#1545)
// so a GPU/CPU template switch is never silent. It is accepted as a plain
// function rather than variadic because the parameter is part of the contract;
// nil is still tolerated for file-only fixtures that do not assert logging, in
// which case no line is recorded. A silent switch on a GPU node is the main risk
// #1535 asked reviewers to close.
func ReconcileCPUComposeOnDisk(path, name, selected, override string, log func(string, ...any)) (bool, error) {
	if !services.HasCPUComposeVariant(name) {
		return false, nil
	}
	existing, canonical, known, err := readKnownCompose(path, name, override)
	if err != nil || !known {
		return false, err
	}
	if canonical != selected && services.ComposeDeclaresNvidiaReservation(canonical) == services.ComposeDeclaresNvidiaReservation(selected) {
		return false, nil
	}
	target, _, err := EnsureNamespacedContainerName(selected, name, override)
	if err != nil {
		return false, err
	}
	changed, err := composerefresh.ReplaceManagedCompose(path, name, existing, target)
	if changed && log != nil {
		flavor := "CPU"
		if services.ComposeDeclaresNvidiaReservation(selected) {
			flavor = "NVIDIA"
		}
		log("compose: %s switched to %s host template", name, flavor)
	}
	return changed, err
}

// RefreshStaleKnownCompose upgrades an unedited, citadel-written embedded
// template (its hash is in KnownComposeHashes) to the selected current one of
// the SAME GPU flavor. It is the narrow start-path complement of the versioned
// refresh sweep, used when a manifest setting needs a variable the older
// template does not yet reference (aceteam-ai/citadel-cli#2200 extra_args): a
// node upgraded by a path that has not yet run the sweep must not be told its
// untouched file is "hand-edited". An operator-edited file (unknown hash), a
// file already equal to selected, and a flavor change (ReconcileCPUComposeOnDisk's
// job) are all left alone. Callers hold the same mutation guard as the other
// start-path reconcilers; this does not restart a service.
func RefreshStaleKnownCompose(path, name, selected, override string) (bool, error) {
	existing, canonical, known, err := readKnownCompose(path, name, override)
	if err != nil || !known {
		return false, err
	}
	if canonical == selected || services.ComposeDeclaresNvidiaReservation(canonical) != services.ComposeDeclaresNvidiaReservation(selected) {
		return false, nil
	}
	target, _, err := EnsureNamespacedContainerName(selected, name, override)
	if err != nil {
		return false, err
	}
	return composerefresh.ReplaceManagedCompose(path, name, existing, target)
}

// readKnownCompose reads an existing embedded compose file and reports whether
// it is byte-identical (after normalizing this override's own container name)
// to a template a prior citadel binary shipped. known is false for a missing
// file or one no citadel binary wrote.
func readKnownCompose(path, name, override string) (existing, canonical string, known bool, err error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", "", false, fmt.Errorf("refusing non-regular embedded compose for %q", name)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", false, err
	}
	existing = string(data)
	canonical = existing
	if strings.TrimSpace(override) != "" {
		// Only this override's exact name can be normalized for the known-hash
		// check. A foreign namespace never acquires ownership by normalization.
		canonical = strings.Replace(canonical, "container_name: "+ContainerName(name, override)+"\n", "container_name: "+ContainerName(name, "")+"\n", 1)
	}
	known = services.KnownComposeHashes[name][fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))]
	return existing, canonical, known, nil
}
