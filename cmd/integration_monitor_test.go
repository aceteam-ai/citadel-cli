package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/provisionedservice"
	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
)

// TestIntegrationDeclarationsReReadRegistryAndEnv pins the no-restart contract:
// declarations are rebuilt from the provisioned-service registry and the bridge
// env on every call, so a changed port or a rotated tenant key is visible on the
// next probe pass.
func TestIntegrationDeclarationsReReadRegistryAndEnv(t *testing.T) {
	setProvisionedStateDir(t)
	nodeDir := t.TempDir()
	t.Setenv("CITADEL_NODE_DIR", nodeDir)
	servicesDir := filepath.Join(nodeDir, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "citadel.yaml"), []byte("services: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(whatsapp.ComposePath(servicesDir), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := whatsapp.SaveEnv(servicesDir, map[string]string{
		"BRIDGE_PORT":    "19091",
		"TENANT_API_KEY": "tenant-key-1",
		"TENANT_ID":      "tenant-1",
	}); err != nil {
		t.Fatal(err)
	}
	reg := provisionedRegistry()
	if err := reg.Register(provisionedservice.Entry{
		Name:       whatsapp.ServiceName,
		Prefix:     whatsappGatewayPrefix,
		Port:       19091,
		Capability: whatsappGatewayCapability,
	}); err != nil {
		t.Fatal(err)
	}

	decls := integrationDeclarations()
	if len(decls) != 1 {
		t.Fatalf("declarations = %+v, want one", decls)
	}
	d := decls[0]
	if d.Integration != "whatsapp" || d.AccountRef != "tenant-1" {
		t.Errorf("identity = %s/%s, want whatsapp/tenant-1", d.Integration, d.AccountRef)
	}
	if d.BaseURL != "http://127.0.0.1:19091" || d.APIKey != "tenant-key-1" {
		t.Errorf("target = %s key %q, want loopback 19091 with tenant-key-1", d.BaseURL, d.APIKey)
	}
	if !d.Managed || d.Restart == nil {
		t.Errorf("managed/restart = %v/%v, want a Citadel-managed bridge", d.Managed, d.Restart == nil)
	}

	// A rotated tenant key is visible without restarting the worker.
	if err := whatsapp.SaveEnv(servicesDir, map[string]string{
		"BRIDGE_PORT":    "19091",
		"TENANT_API_KEY": "tenant-key-2",
		"TENANT_ID":      "tenant-1",
	}); err != nil {
		t.Fatal(err)
	}
	decls = integrationDeclarations()
	if len(decls) != 1 || decls[0].APIKey != "tenant-key-2" {
		t.Fatalf("declarations after key rotation = %+v, want tenant-key-2", decls)
	}

	// A re-provisioned port is visible too.
	if err := reg.Register(provisionedservice.Entry{
		Name:       whatsapp.ServiceName,
		Prefix:     whatsappGatewayPrefix,
		Port:       19092,
		Capability: whatsappGatewayCapability,
	}); err != nil {
		t.Fatal(err)
	}
	decls = integrationDeclarations()
	if len(decls) != 1 || decls[0].BaseURL != "http://127.0.0.1:19092" {
		t.Fatalf("declarations after port change = %+v, want loopback 19092", decls)
	}

	// Removing the registry entry leaves nothing declared, so the monitor has no
	// block to report. The declarations path is read-only and never re-registers
	// a deployed bridge behind our back.
	if err := os.Remove(whatsapp.ComposePath(servicesDir)); err != nil {
		t.Fatal(err)
	}
	if err := reg.Remove(whatsapp.ServiceName); err != nil {
		t.Fatal(err)
	}
	if decls := integrationDeclarations(); len(decls) != 0 {
		t.Fatalf("declarations after removal = %+v, want none", decls)
	}

	// With nothing declared, the provider returns no block and never builds a
	// monitor (and therefore never starts its goroutine).
	holder := newWorkIntegrationMonitor(context.Background())
	if got := holder.health(); got != nil {
		t.Fatalf("health with no declarations = %+v, want nil", got)
	}
	if holder.m != nil {
		t.Fatal("monitor was built with no declarations")
	}
}

// TestRestartWhatsAppBridgeOnlyRestartsService pins the self-heal safety
// property: the bridge is restarted in place, never torn down. `down` would
// remove the Postgres sidecar that holds the linked-session auth state.
func TestRestartWhatsAppBridgeOnlyRestartsService(t *testing.T) {
	var got []string
	prev := runBridgeCompose
	runBridgeCompose = func(_ context.Context, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return nil, nil
	}
	t.Cleanup(func() { runBridgeCompose = prev })

	if err := restartWhatsAppBridge(context.Background(), t.TempDir()); err != nil {
		t.Fatalf("restartWhatsAppBridge() error = %v", err)
	}
	joined := strings.Join(got, " ")
	if !strings.Contains(joined, "restart "+whatsapp.BridgeService) {
		t.Fatalf("compose args = %q, want restart %s", joined, whatsapp.BridgeService)
	}
	for _, forbidden := range []string{" down", " up", "--remove-orphans", " -v"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("compose args = %q contains %q; self-heal must not tear down state", joined, forbidden)
		}
	}
}

// TestIntegrationAccountRefFiltersTenantID pins that a control character or ANSI
// escape in TENANT_ID is filtered before the value reaches the heartbeat or any
// log line.
func TestIntegrationAccountRefFiltersTenantID(t *testing.T) {
	nodeDir := t.TempDir()
	t.Setenv("CITADEL_NODE_DIR", nodeDir)
	servicesDir := writeIntegrationNodeFixture(t, nodeDir, 19099)
	registerWhatsAppFixture(t, 19099)
	if err := whatsapp.SaveEnv(servicesDir, map[string]string{
		"BRIDGE_PORT":    "19099",
		"TENANT_API_KEY": "tenant-key-1",
		"TENANT_ID":      "tenant\x1b[31mred\x07-1",
	}); err != nil {
		t.Fatal(err)
	}

	decls := integrationDeclarations()
	if len(decls) != 1 {
		t.Fatalf("declarations = %+v, want one", decls)
	}
	if got := decls[0].AccountRef; got != "tenant31mred-1" {
		t.Errorf("account_ref = %q, want unsafe bytes filtered", got)
	}
	for _, bad := range []string{"\x1b", "\x07", "["} {
		if strings.Contains(decls[0].AccountRef, bad) {
			t.Errorf("account_ref %q still contains %q", decls[0].AccountRef, bad)
		}
	}
}

// TestContainerRunningTimesOutOnHungDocker pins that the inspect call is bounded
// so a hung Docker daemon cannot freeze the monitor.
func TestContainerRunningTimesOutOnHungDocker(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "docker")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CITADEL_CONTAINER_RUNTIME", "docker")

	prev := containerInspectTimeout
	containerInspectTimeout = 100 * time.Millisecond
	t.Cleanup(func() { containerInspectTimeout = prev })

	start := time.Now()
	if containerRunning("hung-container") {
		t.Fatal("containerRunning() = true for a hung inspect, want false")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("containerRunning took %s, want the inspect bounded by the timeout", elapsed)
	}
}
