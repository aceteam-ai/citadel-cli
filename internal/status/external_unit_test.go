package status

import "testing"

// withExternalServiceProcesses swaps the host-unit attribution seam for a
// fabricated result so no test reads /proc of a real pid.
func withExternalServiceProcesses(t *testing.T, fn func(string) (string, []int, bool)) {
	t.Helper()
	orig := externalServiceProcesses
	externalServiceProcesses = fn
	t.Cleanup(func() { externalServiceProcesses = orig })
}

func withManagedProbeEngines(t *testing.T, names []string) {
	t.Helper()
	orig := managedProbeEngines
	managedProbeEngines = names
	t.Cleanup(func() { managedProbeEngines = orig })
}

// TestManagedEngineExternalUnitFromSystemOwnedAttribution pins that
// ServiceInfo.ExternalUnit (the eviction allowlist key) comes only from the
// system-owned reservation attribution. When that attribution is ambiguous
// (for example the only matching process is a per-user `systemd-run --user
// --unit=ollama`), the engine is still External but names no unit, even though
// a citadel-<name> container is up and the stop-guidance path would name the
// user unit.
func TestManagedEngineExternalUnitFromSystemOwnedAttribution(t *testing.T) {
	withManagedProbeEngines(t, []string{"ollama"})
	running := map[string]bool{"ollama": true}

	cases := []struct {
		name         string
		unit         string
		pids         []int
		external     bool
		wantExternal bool
		wantUnit     string
	}{
		{name: "ambiguous attribution names no unit", external: true, wantExternal: true},
		{name: "single system unit is named", unit: "ollama.service", pids: []int{4242}, external: true, wantExternal: true, wantUnit: "ollama.service"},
		{name: "not external", wantExternal: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withExternalServiceProcesses(t, func(name string) (string, []int, bool) {
				if name != "ollama" {
					return "", nil, false
				}
				return tc.unit, tc.pids, tc.external
			})
			c := &Collector{}
			out := c.collectManagedEngineStatus(running)
			if len(out) != 1 || out[0].Name != "ollama" {
				t.Fatalf("collectManagedEngineStatus = %+v, want one ollama entry", out)
			}
			if out[0].External != tc.wantExternal || out[0].ExternalUnit != tc.wantUnit {
				t.Errorf("External/ExternalUnit = (%t, %q), want (%t, %q)",
					out[0].External, out[0].ExternalUnit, tc.wantExternal, tc.wantUnit)
			}
		})
	}
}

// TestAttachExternalFootprintsDropsContainerFootprint pins that a container's
// VRAM never stands in for an external unit's: when the unit's own PIDs cannot
// be attributed (ambiguous evidence, or a different unit than the one status
// named), the service ends with no footprint, so reservation planning sees zero
// reclaimable VRAM for the unit instead of the container's.
func TestAttachExternalFootprintsDropsContainerFootprint(t *testing.T) {
	cases := []struct {
		name     string
		unit     string
		pids     []int
		external bool
	}{
		{name: "ambiguous", external: true},
		{name: "not external any more"},
		{name: "different unit", unit: "other.service", pids: []int{4242}, external: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withExternalServiceProcesses(t, func(string) (string, []int, bool) {
				return tc.unit, tc.pids, tc.external
			})
			st := &NodeStatus{Services: []ServiceInfo{{
				Name:         "ollama",
				Status:       ServiceStatusRunning,
				External:     true,
				ExternalUnit: "ollama.service",
				Footprint:    &ServiceFootprint{CPUPercent: 3, VRAMBytes: 8 << 30, GPUUtilPercent: 10, HasGPU: true},
			}}}
			(&Collector{}).attachExternalFootprints(st)
			if fp := st.Services[0].Footprint; fp != nil {
				t.Errorf("Footprint = %+v, want nil: container VRAM must not be attributed to the external unit", fp)
			}
		})
	}
}
