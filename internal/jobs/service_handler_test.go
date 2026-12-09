// internal/jobs/service_handler_test.go
package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	embeddedservices "github.com/aceteam-ai/citadel-cli/services"
)

// preDiffusersManifest mirrors a citadel.yaml written before the diffusers
// service was embedded: it lists only vllm/ollama/llamacpp/tei and carries a
// node: block and a capabilities: block that must survive reconciliation.
const preDiffusersManifest = `# citadel.yaml
node:
  name: linux-node
  tags: [rtx-3090, gpu]
  org_id: org_test
services:
  - name: vllm
    compose_file: ./services/vllm.yml
  - name: ollama
    compose_file: ./services/ollama.yml
  - name: llamacpp
    compose_file: ./services/llamacpp.yml
  - name: tei
    compose_file: ./services/tei.yml
capabilities:
  engines:
    - vllm
`

// TestReconcileEmbeddedServiceOnMissingManifest verifies that a node whose
// manifest predates the diffusers service (issue #413) can resolve diffusers
// after the fix: the handler materializes the embedded compose file and
// additively registers the service in citadel.yaml, WITHOUT clobbering the
// existing node:/capabilities:/services entries.
func TestReconcileEmbeddedServiceOnMissingManifest(t *testing.T) {
	if _, ok := embeddedservices.ServiceMap["diffusers"]; !ok {
		t.Fatal("precondition: diffusers must be present in embedded ServiceMap")
	}

	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")
	if err := os.WriteFile(manifestPath, []byte(preDiffusersManifest), 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	h := NewServiceHandler(dir)

	// diffusers must not resolve from the original manifest.
	m, err := h.loadManifest()
	if err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	if _, ok := h.findService(m, "diffusers"); ok {
		t.Fatal("precondition: diffusers unexpectedly present in pre-diffusers manifest")
	}

	// Reconcile: this is what Execute() now does when findService misses but the
	// service is embedded.
	svc, err := h.materializeEmbeddedService("diffusers")
	if err != nil {
		t.Fatalf("materializeEmbeddedService: %v", err)
	}
	if svc.Name != "diffusers" || svc.ComposeFile != "services/diffusers.yml" {
		t.Errorf("materialized service = %+v, want diffusers/services/diffusers.yml", svc)
	}

	// The embedded compose file must be written to disk so resolveComposePath
	// (and docker compose) can find it.
	composePath := filepath.Join(dir, "services", "diffusers.yml")
	if _, err := os.Stat(composePath); err != nil {
		t.Errorf("compose file not materialized at %s: %v", composePath, err)
	}

	// After reconcile, diffusers must resolve from the manifest.
	m2, err := h.loadManifest()
	if err != nil {
		t.Fatalf("loadManifest after reconcile: %v", err)
	}
	if _, ok := h.findService(m2, "diffusers"); !ok {
		t.Fatal("diffusers not startable after reconcile")
	}

	// Anti-clobber: the pre-existing services and the node:/capabilities: blocks
	// must all survive the additive rewrite.
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read reconciled manifest: %v", err)
	}
	got := string(raw)
	for _, want := range []string{"vllm", "ollama", "llamacpp", "tei", "linux-node", "org_test", "capabilities", "engines"} {
		if !strings.Contains(got, want) {
			t.Errorf("reconciled manifest dropped %q:\n%s", want, got)
		}
	}
	names := map[string]int{}
	for _, s := range m2.Services {
		names[s.Name]++
	}
	for _, want := range []string{"vllm", "ollama", "llamacpp", "tei", "diffusers"} {
		if names[want] != 1 {
			t.Errorf("service %q appears %d times, want exactly 1", want, names[want])
		}
	}
}

// TestReconcileEmbeddedServiceIsIdempotent verifies a second materialize is a
// no-op (no duplicate service block, manifest unchanged).
func TestReconcileEmbeddedServiceIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")
	if err := os.WriteFile(manifestPath, []byte(preDiffusersManifest), 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	h := NewServiceHandler(dir)

	if _, err := h.materializeEmbeddedService("diffusers"); err != nil {
		t.Fatalf("first materialize: %v", err)
	}
	first, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read after first: %v", err)
	}
	if _, err := h.materializeEmbeddedService("diffusers"); err != nil {
		t.Fatalf("second materialize: %v", err)
	}
	second, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read after second: %v", err)
	}
	if string(first) != string(second) {
		t.Errorf("second materialize changed the manifest:\nfirst:\n%s\nsecond:\n%s", first, second)
	}

	m, err := h.loadManifest()
	if err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	count := 0
	for _, s := range m.Services {
		if s.Name == "diffusers" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("diffusers appears %d times after two materializes, want 1", count)
	}
}

// TestExecuteReconcilesEmbeddedService drives the actual Execute() gate: a
// SERVICE_STATUS job (the repro command) for diffusers on a pre-diffusers
// manifest must succeed after reconciliation instead of erroring. This proves
// the fallback wiring, not just the materialize helper.
func TestExecuteReconcilesEmbeddedService(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "citadel.yaml"), []byte(preDiffusersManifest), 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	h := NewServiceHandler(dir)

	out, err := h.Execute(JobContext{}, &nexus.Job{
		ID:      "job-1",
		Type:    "SERVICE_STATUS",
		Payload: map[string]string{"service": "diffusers"},
	})
	if err != nil {
		t.Fatalf("Execute SERVICE_STATUS diffusers: unexpected error: %v", err)
	}
	if !strings.Contains(string(out), "diffusers") {
		t.Errorf("status result did not mention diffusers: %s", out)
	}

	// The service is now persisted and startable.
	m, err := h.loadManifest()
	if err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	if _, ok := h.findService(m, "diffusers"); !ok {
		t.Fatal("diffusers not registered in manifest after Execute")
	}
}

// TestExecuteUnknownServiceStillErrors verifies that a service absent from both
// the manifest AND the embedded ServiceMap (e.g. a typo) is not materialized:
// Execute keeps returning the "not found in manifest" error.
func TestExecuteUnknownServiceStillErrors(t *testing.T) {
	const bogus = "definitely-not-a-service"
	if _, ok := embeddedservices.ServiceMap[bogus]; ok {
		t.Skipf("unexpected: %q is a real embedded service", bogus)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "citadel.yaml"), []byte(preDiffusersManifest), 0600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	h := NewServiceHandler(dir)

	_, err := h.Execute(JobContext{}, &nexus.Job{
		ID:      "job-2",
		Type:    "SERVICE_START",
		Payload: map[string]string{"service": bogus},
	})
	if err == nil {
		t.Fatal("expected error for unknown service, got nil")
	}
	if !strings.Contains(err.Error(), "not found in manifest") {
		t.Errorf("error = %q, want it to contain 'not found in manifest'", err)
	}
	// It must not have been materialized.
	if _, statErr := os.Stat(filepath.Join(dir, "services", bogus+".yml")); statErr == nil {
		t.Errorf("unknown service was materialized to disk")
	}
}

// TestComposeEnv_InjectsWorkspace verifies that SERVICE_START exports an
// absolute CITADEL_WORKSPACE to docker compose. The transcribe sidecar compose
// uses ${CITADEL_WORKSPACE:?...}; without this injection a worker started via
// --workspace (or the default path) would have no CITADEL_WORKSPACE in its env
// and compose would fail, leaving the node-local STT path dead. The meeting
// compose has a `:-` default, but citadel still must not rely on it (#1783).
func TestComposeEnv_InjectsWorkspace(t *testing.T) {
	h := NewServiceHandlerWithWorkspace("/etc/citadel", "/home/u/citadel-node/workspace")
	env := h.composeEnv()

	var got string
	found := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "CITADEL_WORKSPACE=") {
			got = strings.TrimPrefix(kv, "CITADEL_WORKSPACE=")
			found = true
		}
	}
	if !found {
		t.Fatal("composeEnv did not set CITADEL_WORKSPACE")
	}
	if got != "/home/u/citadel-node/workspace" {
		t.Errorf("CITADEL_WORKSPACE = %q, want the workspace dir", got)
	}
}

// TestComposeEnv_InjectsHostUIDGID verifies SERVICE_START exports PUID/PGID =
// this node process's own uid/gid, so a PUID/PGID-aware module (the meeting media
// stack) runs as the node owner and writes node-owned files into bind-mounted
// workspace dirs — no cross-UID perms fixup for the recorded WAV.
func TestComposeEnv_InjectsHostUIDGID(t *testing.T) {
	if os.Getuid() < 0 {
		t.Skip("non-POSIX host: PUID/PGID intentionally not injected")
	}
	h := NewServiceHandlerWithWorkspace("/etc/citadel", "/home/u/citadel-node/workspace")
	env := h.composeEnv()

	wantUID := fmt.Sprintf("PUID=%d", os.Getuid())
	wantGID := fmt.Sprintf("PGID=%d", os.Getgid())
	var sawUID, sawGID bool
	for _, kv := range env {
		if kv == wantUID {
			sawUID = true
		}
		if kv == wantGID {
			sawGID = true
		}
	}
	if !sawUID {
		t.Errorf("composeEnv did not export %q", wantUID)
	}
	if !sawGID {
		t.Errorf("composeEnv did not export %q", wantGID)
	}
}

// TestComposeEnv_PUIDTracksHostGetuid pins the specific invariant
// services/meeting-service/entrypoint.sh's PROFILE_DIR migration-chown safety
// argument depends on (citadel-cli#551): PUID must always equal THIS
// process's own os.Getuid(), never a hardcoded or independently-derived
// value. That equality is what guarantees the container's remapped TARGET_UID
// can never diverge from the UID the host-native fallback path
// (internal/platform/meeting_browser.go's preparePersistentProfileDir) uses
// to write the SAME profile path directly. If a future change decouples
// PUID from os.Getuid() (e.g. reading it from config or an env override),
// this test -- not just the entrypoint comment -- should catch it before a
// #551-class stale/cross-UID chown bug reopens for PROFILE_DIR.
func TestComposeEnv_PUIDTracksHostGetuid(t *testing.T) {
	if os.Getuid() < 0 {
		t.Skip("non-POSIX host: PUID intentionally not injected")
	}
	h := NewServiceHandlerWithWorkspace("/etc/citadel", "/home/u/citadel-node/workspace")
	want := fmt.Sprintf("PUID=%d", os.Getuid())
	for _, kv := range h.composeEnv() {
		if strings.HasPrefix(kv, "PUID=") {
			if kv != want {
				t.Fatalf("composeEnv exported %q, want %q (must track os.Getuid())", kv, want)
			}
			return
		}
	}
	t.Fatal("composeEnv did not export PUID")
}

// TestComposeEnv_NoWorkspaceLeavesEnvUntouched verifies that when no workspace
// is configured we do not inject an empty CITADEL_WORKSPACE (which would mount
// the wrong path); transcribe's :? guard should then fail loudly instead.
func TestComposeEnv_NoWorkspaceLeavesEnvUntouched(t *testing.T) {
	h := NewServiceHandler("/etc/citadel")
	for _, kv := range h.composeEnv() {
		if strings.HasPrefix(kv, "CITADEL_WORKSPACE=") {
			// Only acceptable if it was already present in the process env.
			if strings.TrimPrefix(kv, "CITADEL_WORKSPACE=") == "" {
				t.Errorf("injected empty CITADEL_WORKSPACE when workspace unset")
			}
		}
	}
}

// TestFirstPublishedHostEndpoint covers the #415 port-binding parse: given the
// JSON of a container's NetworkSettings.Ports, we return the reachable host
// endpoint (or "" when nothing is published). This is the logic serviceStart
// uses to prove the compose port mapping was actually applied. Pure parse, no
// Docker, so it always runs in CI.
func TestFirstPublishedHostEndpoint(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			// The #415 failure mode: a container that came up with no published
			// ports must yield "" so serviceStart reports no endpoint.
			name: "no published ports",
			in:   `{}`,
			want: "",
		},
		{
			// Container port declared but not bound to the host (null value).
			name: "declared but unbound",
			in:   `{"7860/tcp":null}`,
			want: "",
		},
		{
			// The fixed diffusers mapping: host 7861 -> container 7860.
			name: "diffusers 7861",
			in:   `{"7860/tcp":[{"HostIp":"0.0.0.0","HostPort":"7861"}]}`,
			want: "127.0.0.1:7861",
		},
		{
			// 0.0.0.0 / :: / empty host are normalized to loopback.
			name: "ipv6 wildcard normalized to loopback",
			in:   `{"7860/tcp":[{"HostIp":"::","HostPort":"7861"}]}`,
			want: "127.0.0.1:7861",
		},
		{
			// An explicit host IP is preserved.
			name: "explicit host ip preserved",
			in:   `{"7860/tcp":[{"HostIp":"192.168.1.5","HostPort":"7861"}]}`,
			want: "192.168.1.5:7861",
		},
		{
			// Multiple bindings: the lowest host port wins deterministically
			// regardless of map iteration order.
			name: "lowest host port wins",
			in:   `{"7860/tcp":[{"HostIp":"0.0.0.0","HostPort":"9000"}],"9100/tcp":[{"HostIp":"0.0.0.0","HostPort":"8000"}]}`,
			want: "127.0.0.1:8000",
		},
		{
			name: "malformed json",
			in:   `not json`,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstPublishedHostEndpoint([]byte(tc.in)); got != tc.want {
				t.Errorf("firstPublishedHostEndpoint(%s) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
