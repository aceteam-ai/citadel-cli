package cmd

import (
	"context"
	"path/filepath"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/services"
)

// radiologyModuleName and radiologyContainer are pinned by the radiology module
// source (services/radiology-service). Catalog module compose files author their
// own container_name and are not namespaced by the node-dir override, which
// `citadel work` refuses anyway, so this is a fixed global name.
const (
	radiologyModuleName = "radiology"
	radiologyContainer  = "citadel-radiology"
	// radiologyPasswordKey is the module's generated HTTP secret in its env file.
	radiologyPasswordKey = "RADIOLOGY_HTTP_PASSWORD"
)

// newRadiologyHealthMonitor builds the radiology module's cached Orthanc health
// monitor (citadel-cli#1304, C8 health half), or nil when the node has no
// radiology module. Like the nvr monitor, the gate is the module lockfile, and
// only when that misses, the module's container existing (a hand-started module
// has no lockfile entry). The gate runs once at startup.
//
// The monitor only reads: it never restarts, starts or reconfigures Orthanc.
// The credential is the module's own generated secret, re-read from its env
// file on every probe (so a rotation is picked up) and never logged.
func newRadiologyHealthMonitor() *status.RadiologyMonitor {
	installed := moduleInstalledInLockfile(radiologyModuleName)
	if !radiologyHealthGate(installed, func() bool {
		return containerExists(catalog.SelectContainerRuntime(), radiologyContainer)
	}) {
		return nil
	}
	return status.NewRadiologyMonitor(status.RadiologyMonitorConfig{
		Port:     services.RadiologyHostPort,
		Password: radiologyPassword,
	})
}

// radiologyHealthGate is the pure gate: the lockfile answers first, and the
// container probe is skipped entirely when it does.
func radiologyHealthGate(moduleInstalled bool, containerExists func() bool) bool {
	return moduleInstalled || containerExists()
}

// radiologyPassword reads the module's generated HTTP secret from the node's
// services dir, through catalog.ReadModuleEnvValue's ownership checks.
func radiologyPassword() (string, bool, error) {
	configDir, err := localServiceConfigDir()
	if err != nil {
		return "", false, err
	}
	return radiologyPasswordFrom(filepath.Join(configDir, "services"))
}

// radiologyPasswordFrom is radiologyPassword's pure core, parameterized by the
// services dir so tests never resolve the machine's real node config dir.
func radiologyPasswordFrom(servicesDir string) (string, bool, error) {
	return catalog.ReadModuleEnvValue(servicesDir, radiologyModuleName, radiologyPasswordKey)
}

// moduleInstalledInLockfile reports whether the module lockfile records name.
func moduleInstalledInLockfile(name string) bool {
	lf, err := catalog.LoadLockfile()
	if err != nil || lf == nil {
		return false
	}
	for _, e := range lf.Modules {
		if e.Name == name {
			return true
		}
	}
	return false
}

// containerExists reports whether a container exists at all (running or not)
// through the runtime seam; `inspect` of a missing container exits non-zero.
func containerExists(rt catalog.ContainerRuntime, name string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return rt.EngineCommandContext(ctx, "inspect", "-f", "{{.State.Running}}", name).Run() == nil
}
