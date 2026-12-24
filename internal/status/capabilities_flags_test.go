package status

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

// TestPopulateCapabilityFlagsAlwaysSetsAll verifies that every capability flag
// is non-nil after population, so every heartbeat emits concrete true/false
// values rather than omitting keys (citadel-cli#324, plus h264 in #338).
func TestPopulateCapabilityFlagsAlwaysSetsAll(t *testing.T) {
	caps := &NodeCapabilities{}
	populateCapabilityFlags(caps, 0, config.DefaultPermissions())

	if caps.Console == nil {
		t.Error("Console flag should be populated, got nil")
	}
	if caps.Desktop == nil {
		t.Error("Desktop flag should be populated, got nil")
	}
	if caps.Files == nil {
		t.Error("Files flag should be populated, got nil")
	}
	if caps.GPU == nil {
		t.Error("GPU flag should be populated, got nil")
	}
	if caps.H264 == nil {
		t.Error("H264 flag should be populated, got nil")
	}
}

// writeDesktopPerm writes a node-owned permissions.yaml with the given desktop
// value and returns a provider for it. Capability collection must get this
// provider from production wiring rather than resolving the invoker's HOME.
func writeDesktopPerm(t *testing.T, desktopEnabled bool) func() *config.Permissions {
	t.Helper()
	dir := t.TempDir()
	perms := "desktop: false\n"
	if desktopEnabled {
		perms = "desktop: true\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "permissions.yaml"), []byte(perms), 0600); err != nil {
		t.Fatalf("write perms: %v", err)
	}
	return func() *config.Permissions { return config.LoadPermissions(dir) }
}

// TestCapabilityFlagsDesktopDerivedFromVNCPort verifies the desktop flag under
// the aceteam#6524 opt-in posture: a detected VNC port advertises desktop ONLY
// when the operator has enabled the `desktop` permission. The VNC port is the
// hardware signal; the permission is the consent gate — both must hold. This
// replaces the old assertion that a VNC port alone advertised desktop (which put
// a node's screen on the mesh before the operator opted in — the White Whale
// landmine).
func TestCapabilityFlagsDesktopDerivedFromVNCPort(t *testing.T) {
	t.Run("enabled: vnc port advertises desktop", func(t *testing.T) {
		permissions := writeDesktopPerm(t, true)
		caps := &NodeCapabilities{}
		populateCapabilityFlags(caps, 5900, permissions())
		if caps.Desktop == nil || !*caps.Desktop {
			t.Errorf("Desktop should be true when vncPort > 0 AND desktop is enabled, got %v", caps.Desktop)
		}
	})

	t.Run("disabled: vnc port does NOT advertise desktop", func(t *testing.T) {
		permissions := writeDesktopPerm(t, false)
		caps := &NodeCapabilities{}
		populateCapabilityFlags(caps, 5900, permissions())
		if caps.Desktop == nil || *caps.Desktop {
			t.Errorf("Desktop must stay false when desktop is disabled, even with vncPort > 0, got %v", caps.Desktop)
		}
	})
}

// TestCollectorUsesAuthoritativePermissionsProvider proves the status package
// does not resolve an invoker's ConfigDir. A system worker can run with a node
// directory distinct from the interactive user's HOME; its next heartbeat must
// advertise the policy in the node directory. Temp paths make that distinction
// explicit without reading any machine configuration.
func TestCollectorUsesAuthoritativePermissionsProvider(t *testing.T) {
	invokerDir := t.TempDir()
	nodeDir := t.TempDir()
	t.Setenv("HOME", invokerDir)
	t.Setenv("SUDO_USER", "")

	invoker := config.DefaultPermissions()
	invoker.Desktop = false
	if err := config.SavePermissions(filepath.Join(invokerDir, ".citadel-cli"), invoker); err != nil {
		t.Fatalf("save invoker permissions: %v", err)
	}
	node := config.DefaultPermissions()
	node.Desktop = true
	if err := config.SavePermissions(nodeDir, node); err != nil {
		t.Fatalf("save node permissions: %v", err)
	}

	collector := NewCollector(CollectorConfig{
		PermissionsProvider: func() *config.Permissions { return config.LoadPermissions(nodeDir) },
	})
	caps := &NodeCapabilities{}
	populateCapabilityFlags(caps, 5900, collector.capabilityPermissions())
	if caps.Desktop == nil || !*caps.Desktop {
		t.Fatalf("desktop = %v, want true from node policy rather than invoker policy", caps.Desktop)
	}

	node.Desktop = false
	if err := config.SavePermissions(nodeDir, node); err != nil {
		t.Fatalf("update node permissions: %v", err)
	}
	populateCapabilityFlags(caps, 5900, collector.capabilityPermissions())
	if caps.Desktop == nil || *caps.Desktop {
		t.Fatalf("desktop = %v, want false after node policy update", caps.Desktop)
	}
}

// TestCapabilityFlagsJSONContract verifies the wire format matches the backend
// contract exactly: keys console/desktop/files/gpu/h264, boolean values, inside
// the capabilities object (aceteam#4223, PR #4231; h264 in citadel-cli#338).
func TestCapabilityFlagsJSONContract(t *testing.T) {
	tr := true
	fa := false
	caps := &NodeCapabilities{
		Console: &tr,
		Desktop: &fa,
		Files:   &tr,
		GPU:     &fa,
		H264:    &tr,
	}
	b, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	got := string(b)

	for _, want := range []string{
		`"console":true`,
		`"desktop":false`,
		`"files":true`,
		`"gpu":false`,
		`"h264":true`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("capabilities JSON missing %q; got %s", want, got)
		}
	}
}

// TestPopulateServicesAdvertisesRunnableSet verifies that AvailableServices is
// populated with the serving services this build can deploy (embedded
// ServiceMap keys) so the fabric can schedule engine-specific deploys to
// capable nodes (aceteam#4483). Asserts concrete known keys rather than
// comparing to GetAvailableServices() (which would be circular).
func TestPopulateServicesAdvertisesRunnableSet(t *testing.T) {
	caps := &NodeCapabilities{}
	populateServices(caps, "linux", func() int { return 1 })

	if len(caps.AvailableServices) == 0 {
		t.Fatal("AvailableServices should be populated, got empty")
	}

	set := make(map[string]bool, len(caps.AvailableServices))
	for _, s := range caps.AvailableServices {
		set[s] = true
	}
	for _, want := range []string{"vllm", "ollama", "diffusers"} {
		if !set[want] {
			t.Errorf("AvailableServices missing %q; got %v", want, caps.AvailableServices)
		}
	}

	// Sorted output keeps heartbeats deterministic.
	for i := 1; i < len(caps.AvailableServices); i++ {
		if caps.AvailableServices[i-1] > caps.AvailableServices[i] {
			t.Errorf("AvailableServices not sorted: %v", caps.AvailableServices)
			break
		}
	}
}

// TestAvailableServicesJSONContract verifies the wire format: an
// "available_services" array nested inside the capabilities object, distinct
// from the top-level NodeStatus.Services (aceteam#4483).
func TestAvailableServicesJSONContract(t *testing.T) {
	caps := &NodeCapabilities{
		AvailableServices: []string{"diffusers", "ollama", "vllm"},
	}
	b, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	got := string(b)
	if !strings.Contains(got, `"available_services":["diffusers","ollama","vllm"]`) {
		t.Errorf("capabilities JSON missing available_services array; got %s", got)
	}
}

func TestCollectorPublishesLiveJobTypes(t *testing.T) {
	calls := 0
	collector := NewCollector(CollectorConfig{
		JobTypes: func() []string {
			calls++
			return []string{"FILE_LIST", "FILE_READ", "SERVICE_STATUS"}
		},
	})
	status, err := collector.Collect()
	if err != nil {
		t.Fatalf("Collect() error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("JobTypes provider calls = %d, want 1", calls)
	}
	got := strings.Join(status.Capabilities.JobTypes, ",")
	if got != "FILE_LIST,FILE_READ,SERVICE_STATUS" {
		t.Fatalf("capabilities.job_types = %q, want live handler set", got)
	}
}

func TestJobTypesJSONContract(t *testing.T) {
	caps := &NodeCapabilities{JobTypes: []string{"FILE_LIST", "FILE_READ", "SERVICE_STATUS"}}
	b, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	got := string(b)
	if !strings.Contains(got, `"job_types":["FILE_LIST","FILE_READ","SERVICE_STATUS"]`) {
		t.Errorf("capabilities JSON missing job_types array; got %s", got)
	}
}

// TestNodeStatusCapabilitiesKeyPresent verifies the capabilities block is
// emitted under the "capabilities" key on NodeStatus (the heartbeat payload),
// matching CitadelStatus.capabilities on the backend.
func TestNodeStatusCapabilitiesKeyPresent(t *testing.T) {
	tr := true
	st := &NodeStatus{
		Version:      StatusVersion,
		Capabilities: &NodeCapabilities{Console: &tr},
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if !strings.Contains(string(b), `"capabilities":`) {
		t.Errorf("NodeStatus JSON missing capabilities key; got %s", string(b))
	}
}

func TestPopulateServicesWithholdsCUDAOnlyOnPositiveAbsence(t *testing.T) {
	for _, count := range []int{0, 1, -1} {
		caps := &NodeCapabilities{}
		populateServices(caps, "linux", func() int { return count })
		set := map[string]bool{}
		for _, name := range caps.AvailableServices {
			set[name] = true
		}
		for _, name := range []string{"bonsai", "unlimited-ocr", "vllm", "sglang", "diffusers", "omnivoice"} {
			if set[name] != (count != 0) {
				t.Fatal("heartbeat advertised wrong host set", name, count)
			}
		}
		if !set["ollama"] || !set["llamacpp"] {
			t.Fatal("CPU variants missing")
		}
	}
}

func TestPopulateServicesRetainsOnlyLiveServingVLLM(t *testing.T) {
	for _, tc := range []struct {
		name    string
		service ServiceInfo
		want    bool
	}{
		{name: "serving", service: ServiceInfo{Name: "vllm", Status: ServiceStatusRunning, Health: HealthStatusOK, Port: 58000}, want: true},
		{name: "stopped", service: ServiceInfo{Name: "vllm", Status: "stopped", Health: HealthStatusOK, Port: 58000}},
		{name: "starting", service: ServiceInfo{Name: "vllm", Status: ServiceStatusRunning, Health: HealthStatusStarting, Port: 58000}},
		{name: "unconfirmed", service: ServiceInfo{Name: "vllm", Status: ServiceStatusRunning, Port: 58000}},
		{name: "no endpoint", service: ServiceInfo{Name: "vllm", Status: ServiceStatusRunning, Health: HealthStatusOK}},
		{name: "not adoptable", service: ServiceInfo{Name: "sglang", Status: ServiceStatusRunning, Health: HealthStatusOK, Port: 58000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := &NodeCapabilities{Engines: []string{"vllm"}}
			populateServices(caps, "linux", func() int { return 0 }, tc.service)
			if slices.Contains(caps.AvailableServices, "vllm") != tc.want {
				t.Fatal("wrong live adoption advertisement", caps.AvailableServices)
			}
			if slices.Contains(caps.AvailableServices, "sglang") {
				t.Fatal("non-adoptable service advertised")
			}
		})
	}
	caps := &NodeCapabilities{Engines: []string{"vllm"}}
	populateServices(caps, "linux", func() int { return 0 })
	if slices.Contains(caps.AvailableServices, "vllm") {
		t.Fatal("cached engine was treated as serving")
	}
}

func TestCobrowseRecoveryCapabilityJSONAndLiveProvider(t *testing.T) {
	enabled := true
	c := NewCollector(CollectorConfig{CobrowseJobRecovery: func() bool { return enabled }})
	for _, want := range []bool{true, false} {
		enabled = want
		st, err := c.Collect()
		if err != nil {
			t.Fatal(err)
		}
		if st.Capabilities.CobrowseJobRecovery == nil || *st.Capabilities.CobrowseJobRecovery != want {
			t.Fatal("stale recovery capability")
		}
		b, _ := json.Marshal(st.Capabilities)
		if !strings.Contains(string(b), `"cobrowse_job_recovery":`+strconv.FormatBool(want)) {
			t.Fatalf("wrong wire key: %s", b)
		}
	}
	cached := true
	c = NewCollector(CollectorConfig{Capabilities: &NodeCapabilities{CobrowseJobRecovery: &cached}})
	st, err := c.Collect()
	if err != nil {
		t.Fatal(err)
	}
	if st.Capabilities.CobrowseJobRecovery != nil {
		t.Fatal("cached capability survived missing live provider")
	}
}

func TestPopulateServicesAdvertisesLlamAmpereOnlyOnAmpere(t *testing.T) {
	original := engineGPUComputeCapsFn
	t.Cleanup(func() { engineGPUComputeCapsFn = original })
	for _, tc := range []struct {
		caps []string
		want bool
	}{{[]string{"8.6"}, true}, {[]string{"8.9"}, false}, {[]string{"8.6", "8.0"}, false}, {nil, false}} {
		engineGPUComputeCapsFn = func() []string { return tc.caps }
		caps := &NodeCapabilities{}
		populateServices(caps, "linux", func() int { return 1 })
		if slices.Contains(caps.AvailableServices, "llamampere") != tc.want {
			t.Errorf("caps %v: advertised = %v, want llamampere=%v", tc.caps, caps.AvailableServices, tc.want)
		}
		if !slices.Contains(caps.AvailableServices, "llamacpp") {
			t.Errorf("caps %v: llamacpp withheld", tc.caps)
		}
	}
}
