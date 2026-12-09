package capabilities

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestValidateTag(t *testing.T) {
	tests := []struct {
		tag  string
		want bool
	}{
		{"gpu:rtx4090", true},
		{"llm:llama3", true},
		{"cpu:general", true},
		{"vram:24gb", true},
		{"gpu:a100-sxm", true},
		{"llm:mistral-7b.v0.1", true},
		{"", false},
		{"GPU:RTX4090", false},   // uppercase not allowed
		{"../etc/passwd", false}, // path traversal
		{" gpu:rtx4090", false},  // leading space
		{"gpu rtx4090", false},   // space in middle
	}
	for _, tt := range tests {
		t.Run(tt.tag, func(t *testing.T) {
			if got := ValidateTag(tt.tag); got != tt.want {
				t.Errorf("ValidateTag(%q) = %v, want %v", tt.tag, got, tt.want)
			}
		})
	}
}

func TestNormalizeGPUName(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"NVIDIA GeForce RTX 4090", "rtx4090"},
		{"NVIDIA GeForce RTX 3080 Ti", "rtx3080ti"},
		{"Tesla A100", "a100"},
		{"NVIDIA A100-SXM4-80GB", "a100"},
		{"NVIDIA H100", "h100"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NormalizeGPUName(tt.name)
			if got != tt.want {
				t.Errorf("NormalizeGPUName(%q) = %q, want %q", tt.name, got, tt.want)
			}
		})
	}
}

func TestNormalizeVRAM(t *testing.T) {
	tests := []struct {
		mb   string
		want string
	}{
		{"24576", "24"},
		{"81920", "80"},
		{"16384", "16"},
		{"", ""},
		{"0", ""},
	}
	for _, tt := range tests {
		t.Run(tt.mb, func(t *testing.T) {
			got := NormalizeVRAM(tt.mb)
			if got != tt.want {
				t.Errorf("NormalizeVRAM(%q) = %q, want %q", tt.mb, got, tt.want)
			}
		})
	}
}

func TestNormalizeModelName(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"llama3", "llama3"},
		{"mistral-7b", "mistral-7b"},
		{"codellama/CodeLlama-13b", "codellama-codellama-13b"},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NormalizeModelName(tt.name)
			if got != tt.want {
				t.Errorf("NormalizeModelName(%q) = %q, want %q", tt.name, got, tt.want)
			}
		})
	}
}

func TestParseTags(t *testing.T) {
	caps := ParseTags("gpu:rtx4090,llm:llama3,cpu:general")
	if len(caps) != 3 {
		t.Fatalf("expected 3 capabilities, got %d", len(caps))
	}
	if caps[0].Tag != "gpu:rtx4090" {
		t.Errorf("first tag = %q, want %q", caps[0].Tag, "gpu:rtx4090")
	}
	if caps[0].Category != "gpu" {
		t.Errorf("first category = %q, want %q", caps[0].Category, "gpu")
	}
}

func TestResolveQueues(t *testing.T) {
	caps := []Capability{
		{Tag: "gpu:rtx4090", Category: "gpu"},
		{Tag: "llm:llama3", Category: "llm"},
		{Tag: "cpu:general", Category: "cpu"},
	}
	queues := ResolveQueues(caps, "jobs:v1:gpu-general")
	// Should have gpu:rtx4090 queue, llm:llama3 queue, and base queue
	if len(queues) != 3 {
		t.Fatalf("expected 3 queues, got %d: %v", len(queues), queues)
	}
	expected := map[string]bool{
		"jobs:v1:tag:gpu:rtx4090": true,
		"jobs:v1:tag:llm:llama3":  true,
		"jobs:v1:gpu-general":     true,
	}
	for _, q := range queues {
		if !expected[q] {
			t.Errorf("unexpected queue: %q", q)
		}
	}
}

func TestGPUInferenceQueues(t *testing.T) {
	// GPU node: gets gpu-general base + gpu/vram tag queues, never cpu-general.
	gpu := &NodeCapabilities{
		GPU:  &GPUCapabilities{Count: 1, Devices: []GPUDevice{{Name: "NVIDIA GeForce RTX 3090", Tag: "rtx3090", VRAMTag: "24gb"}}},
		Tags: []string{"gpu:rtx3090", "vram:24gb", "cpu:general"},
	}
	queues := GPUInferenceQueues(gpu)
	got := make(map[string]bool, len(queues))
	for _, q := range queues {
		got[q] = true
	}
	if !got["jobs:v1:gpu-general"] {
		t.Errorf("GPU node must consume jobs:v1:gpu-general; got %v", queues)
	}
	if !got["jobs:v1:tag:gpu:rtx3090"] {
		t.Errorf("GPU node must consume its gpu tag queue; got %v", queues)
	}
	for _, q := range queues {
		if q == "jobs:v1:cpu-general" || q == "jobs:v1:tag:cpu:general" {
			t.Errorf("cpu tag must not produce a queue; got %v", queues)
		}
	}

	// No-GPU node: must NOT join the gpu-general base queue.
	if q := GPUInferenceQueues(&NodeCapabilities{Tags: []string{"cpu:general"}}); q != nil {
		t.Errorf("CPU-only node must not subscribe to any GPU queue; got %v", q)
	}
	// GPU present but zero devices, and nil caps: also nil.
	if q := GPUInferenceQueues(&NodeCapabilities{GPU: &GPUCapabilities{}}); q != nil {
		t.Errorf("GPU with no devices must return nil; got %v", q)
	}
	if q := GPUInferenceQueues(nil); q != nil {
		t.Errorf("nil caps must return nil; got %v", q)
	}
}

func TestInferenceQueues(t *testing.T) {
	// A discrete GPU is not evidence that an engine is serving.
	gpu := &NodeCapabilities{
		GPU:  &GPUCapabilities{Count: 1, Devices: []GPUDevice{{Name: "NVIDIA GeForce RTX 3090", Tag: "rtx3090", VRAMTag: "24gb"}}},
		Tags: []string{"gpu:rtx3090", "vram:24gb"},
	}
	if q := InferenceQueues(gpu, false); len(q) != 0 {
		t.Errorf("idle GPU node must not consume inference queues; got %v", q)
	}
	q := InferenceQueues(gpu, true)
	found := false
	for _, name := range q {
		if name == "jobs:v1:gpu-general" {
			found = true
		}
	}
	if !found {
		t.Errorf("serving GPU node must consume jobs:v1:gpu-general; got %v", q)
	}

	// No-GPU node that IS serving (Apple Silicon + native ollama): must join the
	// gpu-general base queue so a target_node-pinned inference job arrives.
	noGPU := &NodeCapabilities{Tags: []string{"cpu:general"}}
	if q := InferenceQueues(noGPU, true); len(q) != 1 || q[0] != "jobs:v1:gpu-general" {
		t.Errorf("non-GPU serving node must subscribe to exactly [jobs:v1:gpu-general]; got %v", q)
	}

	// No-GPU node serving nothing: no inference queue.
	if q := InferenceQueues(noGPU, false); q != nil {
		t.Errorf("non-GPU non-serving node must not subscribe to any inference queue; got %v", q)
	}

	// nil caps: serving still governs the base-queue subscription.
	if q := InferenceQueues(nil, true); len(q) != 1 || q[0] != "jobs:v1:gpu-general" {
		t.Errorf("nil caps serving node must subscribe to [jobs:v1:gpu-general]; got %v", q)
	}
	if q := InferenceQueues(nil, false); q != nil {
		t.Errorf("nil caps non-serving node must return nil; got %v", q)
	}
}

func TestTagsHelper(t *testing.T) {
	caps := []Capability{
		{Tag: "gpu:rtx4090"},
		{Tag: "llm:llama3"},
	}
	tags := Tags(caps)
	if len(tags) != 2 || tags[0] != "gpu:rtx4090" || tags[1] != "llm:llama3" {
		t.Errorf("Tags() = %v, want [gpu:rtx4090, llm:llama3]", tags)
	}
}

func TestGPUDevice(t *testing.T) {
	dev := GPUDevice{
		Name:    "NVIDIA GeForce RTX 3090",
		VRAMMb:  24576,
		Tag:     "rtx3090",
		VRAMTag: "24gb",
	}

	if dev.Name != "NVIDIA GeForce RTX 3090" {
		t.Errorf("Name = %q, want %q", dev.Name, "NVIDIA GeForce RTX 3090")
	}
	if dev.VRAMMb != 24576 {
		t.Errorf("VRAMMb = %d, want %d", dev.VRAMMb, 24576)
	}
	if dev.Tag != "rtx3090" {
		t.Errorf("Tag = %q, want %q", dev.Tag, "rtx3090")
	}
	if dev.VRAMTag != "24gb" {
		t.Errorf("VRAMTag = %q, want %q", dev.VRAMTag, "24gb")
	}
}

func TestGPUCapabilities(t *testing.T) {
	caps := GPUCapabilities{
		Devices: []GPUDevice{
			{Name: "RTX 3090", VRAMMb: 24576, Tag: "rtx3090", VRAMTag: "24gb"},
			{Name: "RTX 3090", VRAMMb: 24576, Tag: "rtx3090", VRAMTag: "24gb"},
		},
		Count: 2,
	}

	if caps.Count != 2 {
		t.Errorf("Count = %d, want 2", caps.Count)
	}
	if len(caps.Devices) != 2 {
		t.Errorf("len(Devices) = %d, want 2", len(caps.Devices))
	}
}

func TestNodeCapabilities(t *testing.T) {
	nodeCaps := NodeCapabilities{
		GPU: &GPUCapabilities{
			Devices: []GPUDevice{
				{Name: "RTX 4090", VRAMMb: 24576, Tag: "rtx4090", VRAMTag: "24gb"},
			},
			Count: 1,
		},
		Engines: []string{"vllm"},
		Tags:    []string{"gpu:rtx4090", "vram:24gb", "engine:vllm", "cpu:general"},
	}

	if nodeCaps.GPU == nil {
		t.Fatal("GPU should not be nil")
	}
	if nodeCaps.GPU.Count != 1 {
		t.Errorf("GPU.Count = %d, want 1", nodeCaps.GPU.Count)
	}
	if len(nodeCaps.Engines) != 1 || nodeCaps.Engines[0] != "vllm" {
		t.Errorf("Engines = %v, want [vllm]", nodeCaps.Engines)
	}
	if len(nodeCaps.Tags) != 4 {
		t.Errorf("len(Tags) = %d, want 4", len(nodeCaps.Tags))
	}
}

func TestGPUCapabilities_DriverNotLoaded_NoRoutingTags(t *testing.T) {
	// Simulate the scenario where lspci detects hardware but nvidia-smi fails.
	// The device has Name set but Tag/VRAMTag empty, so DetectNodeCapabilities
	// must NOT produce gpu: or vram: routing tags.
	gpuCaps := &GPUCapabilities{
		Devices: []GPUDevice{
			{Name: "NVIDIA Corporation GA102 [GeForce RTX 3090]"},
			// Tag and VRAMTag intentionally empty
		},
		Count:        1,
		DriverStatus: "not_loaded",
		DriverError:  "NVIDIA drivers not loaded. Install drivers with: sudo apt install nvidia-driver-<version>",
	}

	// Build tags using the same logic as DetectNodeCapabilities
	caps := &NodeCapabilities{GPU: gpuCaps}
	seen := make(map[string]bool)
	for i, dev := range gpuCaps.Devices {
		if dev.Tag != "" {
			tag := "gpu:" + dev.Tag
			if !seen[tag] {
				seen[tag] = true
				caps.Tags = append(caps.Tags, tag)
			}
		}
		if dev.VRAMTag != "" {
			tag := "vram:" + dev.VRAMTag
			if !seen[tag] {
				seen[tag] = true
				caps.Tags = append(caps.Tags, tag)
			}
		}
		if dev.Tag != "" && dev.VRAMTag != "" {
			indexedTag := fmt.Sprintf("gpu:%d:%s:%s", i, dev.Tag, dev.VRAMTag)
			if ValidateTag(indexedTag) {
				caps.Tags = append(caps.Tags, indexedTag)
			}
		}
	}
	caps.Tags = append(caps.Tags, "cpu:general")

	// Verify: only cpu:general should be present, no gpu: or vram: tags
	for _, tag := range caps.Tags {
		if tag != "cpu:general" {
			t.Errorf("driver-down GPU should not produce routing tag %q", tag)
		}
	}

	// Verify the GPU info is still present for display
	if caps.GPU == nil || len(caps.GPU.Devices) == 0 {
		t.Error("GPU devices should still be populated for display")
	}
	if caps.GPU.DriverStatus != "not_loaded" {
		t.Errorf("DriverStatus = %q, want %q", caps.GPU.DriverStatus, "not_loaded")
	}
	if caps.GPU.DriverError == "" {
		t.Error("DriverError should contain a helpful message")
	}
}

func TestDetectNodeCapabilities_NoGPU(t *testing.T) {
	// When nvidia-smi is not available, GPU should be nil but function should not panic
	caps := DetectNodeCapabilities()
	if caps == nil {
		t.Fatal("DetectNodeCapabilities should never return nil")
	}
	// Should always have cpu:general tag
	hasCPU := false
	for _, tag := range caps.Tags {
		if tag == "cpu:general" {
			hasCPU = true
			break
		}
	}
	if !hasCPU {
		t.Error("Tags should always contain cpu:general")
	}
}

func TestMatchEngines(t *testing.T) {
	tests := []struct {
		name       string
		containers []string
		want       []string
		notWant    []string
	}{
		{
			name:       "ollama container does not produce llamacpp",
			containers: []string{"ollama-server"},
			want:       []string{"ollama"},
			notWant:    []string{"llamacpp"},
		},
		{
			name:       "llama container without ollama produces llamacpp",
			containers: []string{"llama-cpp-server"},
			want:       []string{"llamacpp"},
			notWant:    []string{"ollama"},
		},
		{
			name:       "llamacpp keyword matches directly",
			containers: []string{"citadel-llamacpp"},
			want:       []string{"llamacpp"},
			notWant:    nil,
		},
		{
			name:       "sglang container detected",
			containers: []string{"citadel-sglang"},
			want:       []string{"sglang"},
			notWant:    []string{"vllm", "ollama", "llamacpp"},
		},
		{
			name:       "multiple engines detected independently",
			containers: []string{"citadel-vllm", "citadel-ollama", "citadel-sglang"},
			want:       []string{"vllm", "ollama", "sglang"},
			notWant:    []string{"llamacpp"},
		},
		{
			name:       "empty input returns nil",
			containers: []string{""},
			want:       nil,
			notWant:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := matchEngines(tt.containers)

			gotSet := make(map[string]bool)
			for _, e := range got {
				gotSet[e] = true
			}

			for _, w := range tt.want {
				if !gotSet[w] {
					t.Errorf("matchEngines(%v) missing expected engine %q, got %v", tt.containers, w, got)
				}
			}
			for _, nw := range tt.notWant {
				if gotSet[nw] {
					t.Errorf("matchEngines(%v) should NOT contain %q, got %v", tt.containers, nw, got)
				}
			}
		})
	}
}

func TestResolveQueuesWithEngines(t *testing.T) {
	caps := []Capability{
		{Tag: "gpu:rtx3090", Category: "gpu"},
		{Tag: "vram:24gb", Category: "vram"},
		{Tag: "engine:vllm", Category: "engine"},
		{Tag: "cpu:general", Category: "cpu"},
	}
	queues := ResolveQueues(caps, "jobs:v1:gpu-general")

	// Should have gpu:rtx3090 queue, vram:24gb queue, engine:vllm queue, and base queue
	// cpu:general is excluded (handled by base queue)
	expected := map[string]bool{
		"jobs:v1:tag:gpu:rtx3090": true,
		"jobs:v1:tag:vram:24gb":   true,
		"jobs:v1:tag:engine:vllm": true,
		"jobs:v1:gpu-general":     true,
	}
	if len(queues) != len(expected) {
		t.Fatalf("expected %d queues, got %d: %v", len(expected), len(queues), queues)
	}
	for _, q := range queues {
		if !expected[q] {
			t.Errorf("unexpected queue: %q", q)
		}
	}
}

func TestMeetingCapable(t *testing.T) {
	// The meeting tag requires ALL three deps: audio stack, Chromium, and Xvfb.
	cases := []struct {
		audio, chrome, xvfb bool
		want                bool
	}{
		{true, true, true, true},
		{false, true, true, false},
		{true, false, true, false},
		{true, true, false, false},
		{false, false, false, false},
	}
	for _, c := range cases {
		if got := meetingCapable(c.audio, c.chrome, c.xvfb); got != c.want {
			t.Errorf("meetingCapable(audio=%v,chrome=%v,xvfb=%v) = %v, want %v",
				c.audio, c.chrome, c.xvfb, got, c.want)
		}
	}

	// The "meeting" tag itself must be a valid capability tag or the live
	// aggregator would silently drop it.
	if !ValidateTag("meeting") {
		t.Error(`ValidateTag("meeting") = false; the meeting tag would be dropped`)
	}
}

func TestMeetingTagEnabled(t *testing.T) {
	// The `meeting` tag advertises only when the persisted toggle is enabled AND
	// the node deps are present. The toggle defaults on (config.DefaultMeeting),
	// so the default+deps case advertises; an explicit opt-out keeps it off even
	// with deps present.
	cases := []struct {
		name    string
		enabled bool
		depsOK  bool
		want    bool
	}{
		{"enabled (default), deps present -> advertise", true, true, true},
		{"enabled, deps missing -> no advertise", true, false, false},
		{"opted out, deps present -> no advertise", false, true, false},
		{"opted out, deps missing -> no advertise", false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := meetingTagEnabled(c.enabled, c.depsOK); got != c.want {
				t.Errorf("meetingTagEnabled(enabled=%v, depsOK=%v) = %v, want %v",
					c.enabled, c.depsOK, got, c.want)
			}
		})
	}
}

func TestMeetingCapabilitySignal(t *testing.T) {
	// A node is meeting-capable via EITHER the containerized module (healthy) OR
	// the legacy host stack. Container is preferred, but the host fallback keeps
	// pre-provisioned nodes working (#514 backwards-compat house rule).
	cases := []struct {
		name          string
		moduleHealthy bool
		legacyHostOK  bool
		want          bool
	}{
		{"module healthy -> capable", true, false, true},
		{"legacy host stack only -> capable (fallback)", false, true, true},
		{"both present -> capable", true, true, true},
		{"neither -> not capable", false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := meetingCapabilitySignal(c.moduleHealthy, c.legacyHostOK); got != c.want {
				t.Errorf("meetingCapabilitySignal(module=%v, legacy=%v) = %v, want %v",
					c.moduleHealthy, c.legacyHostOK, got, c.want)
			}
		})
	}
}

func TestMeetingModuleInstalled(t *testing.T) {
	dir := t.TempDir()
	// Not installed: no services/meeting.yml marker.
	if meetingModuleInstalled(dir) {
		t.Error("meetingModuleInstalled = true for a clean config dir, want false")
	}
	// Install marker: `citadel module install` copies the compose to
	// <configDir>/services/meeting.yml.
	svcDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(svcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(svcDir, "meeting.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !meetingModuleInstalled(dir) {
		t.Error("meetingModuleInstalled = false after writing the install marker, want true")
	}
}

// The install marker is resolved from the node dir supplied by NodeDirHook (the
// dir the manifest is read from), not platform.ConfigDir().
func TestMeetingNodeDirUsesHook(t *testing.T) {
	prev := NodeDirHook
	t.Cleanup(func() { NodeDirHook = prev })

	nodeDir := t.TempDir()
	NodeDirHook = func() string { return nodeDir }
	if got := meetingNodeDir(); got != nodeDir {
		t.Fatalf("meetingNodeDir() = %q, want hook dir %q", got, nodeDir)
	}
	if meetingModuleInstalled(meetingNodeDir()) {
		t.Fatal("installed before marker exists")
	}
	if err := os.MkdirAll(filepath.Join(nodeDir, "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "services", "meeting.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !meetingModuleInstalled(meetingNodeDir()) {
		t.Fatal("marker in hook dir not detected")
	}

	// An empty hook result falls back to platform.ConfigDir().
	NodeDirHook = func() string { return "" }
	if got := meetingNodeDir(); got != platform.ConfigDir() {
		t.Errorf("fallback = %q, want platform.ConfigDir()", got)
	}
}

// meetingModuleHealthy must look for the install marker under the node dir from
// NodeDirHook, not platform.ConfigDir(): a marker only under ConfigDir()
// must not count.
func TestMeetingModuleHealthyUsesNodeDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	prevHook, prevProbe := NodeDirHook, meetingHealthProbe
	t.Cleanup(func() { NodeDirHook, meetingHealthProbe = prevHook, prevProbe })
	meetingHealthProbe = func() bool { return true }

	cfgSvc := filepath.Join(platform.ConfigDir(), "services")
	if err := os.MkdirAll(cfgSvc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgSvc, "meeting.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	nodeDir := t.TempDir()
	NodeDirHook = func() string { return nodeDir }
	if meetingModuleHealthy() {
		t.Fatal("healthy with marker only under ConfigDir(); node dir must be used")
	}

	if err := os.MkdirAll(filepath.Join(nodeDir, "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "services", "meeting.yml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !meetingModuleHealthy() {
		t.Fatal("not healthy with marker under the node dir")
	}
}
