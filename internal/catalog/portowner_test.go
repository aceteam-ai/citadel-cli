package catalog

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubPortPublications replaces the runtime-query seam for one test.
func stubPortPublications(t *testing.T, pubs []containerPublication) {
	t.Helper()
	prev := portOwnerPublicationsFn
	portOwnerPublicationsFn = func() []containerPublication { return pubs }
	t.Cleanup(func() { portOwnerPublicationsFn = prev })
}

// writeNodeManifest writes <configDir>/citadel.yaml and returns configDir. The
// services dir is configDir/services.
func writeNodeManifest(t *testing.T, configDir, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(configDir, "services"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "citadel.yaml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestParsePublishedPorts(t *testing.T) {
	tests := []struct {
		name       string
		in         string
		want       []int
		wantAbsent []int
	}{
		{name: "single ipv4", in: "0.0.0.0:8207->8102/tcp", want: []int{8207}},
		{name: "loopback ipv4", in: "127.0.0.1:8207->8102/tcp", want: []int{8207}},
		{name: "ipv6 bind", in: "[::]:8207->8102/tcp", want: []int{8207}},
		{name: "unpublished has no host side", in: "8102/tcp", wantAbsent: []int{8102}},
		{name: "multiple mappings", in: "0.0.0.0:8207->8102/tcp, 0.0.0.0:8208->9223/tcp", want: []int{8207, 8208}},
		{
			name: "published range",
			in:   "0.0.0.0:8207-8208->8102-8103/tcp",
			want: []int{8207, 8208},
		},
		{name: "empty", in: "", wantAbsent: []int{8207}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParsePublishedPorts(tt.in)
			for _, p := range tt.want {
				if !containsPort(got, p) {
					t.Errorf("ParsePublishedPorts(%q) = %v, want it to include %d", tt.in, got, p)
				}
			}
			for _, p := range tt.wantAbsent {
				if containsPort(got, p) {
					t.Errorf("ParsePublishedPorts(%q) = %v, want it NOT to include %d", tt.in, got, p)
				}
			}
		})
	}
}

func containsPort(ports []int, want int) bool {
	for _, p := range ports {
		if p == want {
			return true
		}
	}
	return false
}

func TestHostPortsInComposeError(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []int
	}{
		{
			name: "docker bind failure",
			in:   "Error response from daemon: failed to bind host port 0.0.0.0:8207/tcp: address already in use",
			want: []int{8207},
		},
		{
			name: "compose port already allocated",
			in:   "Bind for 0.0.0.0:8207 failed: port is already allocated",
			want: []int{8207},
		},
		{
			name: "userland proxy",
			in:   "Error starting userland proxy: listen tcp4 0.0.0.0:8207: bind: address already in use",
			want: []int{8207},
		},
		{
			name: "range",
			in:   "Bind for 0.0.0.0:8207-8208 failed: address already in use",
			want: []int{8207, 8208},
		},
		{name: "unrelated failure", in: "Error response from daemon: pull access denied", want: nil},
		{name: "image ref port is not a conflict", in: "failed to pull registry:5000/app", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HostPortsInComposeError(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("HostPortsInComposeError(%q) = %v, want %v", tt.in, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("HostPortsInComposeError(%q) = %v, want %v", tt.in, got, tt.want)
				}
			}
		})
	}
}

func TestFindPortOwners_OwnershipClassification(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, `node:
  name: test
services:
  - name: vllm
    compose_file: ./services/vllm.yml
  - name: whatsapp
    compose_file: ./services/whatsapp.yml
`)
	if err := os.WriteFile(filepath.Join(servicesDir, "vllm.yml"),
		[]byte("services:\n  vllm:\n    container_name: citadel-vllm\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// The WhatsApp bridge's real container is <project>-bridge-N, i.e. NOT a
	// manifest-declared container_name -- only its compose labels identify it.
	if err := os.WriteFile(filepath.Join(servicesDir, "whatsapp.yml"),
		[]byte("services:\n  bridge:\n    image: ghcr.io/x/bridge:latest\n"), 0600); err != nil {
		t.Fatal(err)
	}

	stubPortPublications(t, []containerPublication{
		// Manifest container_name match -> managed.
		{Name: "citadel-vllm", Ports: []int{8000}},
		// Compose labels inside the services dir -> managed, service from the
		// compose file name.
		{Name: "myproj-bridge-1", Ports: []int{8100}, ConfigFiles: filepath.Join(servicesDir, "whatsapp.yml")},
		// Name-only lookalike: not in the manifest, no citadel labels -> unmanaged.
		// This is the #1782 review case: the module being installed is never in
		// the manifest yet, so a hand-run `citadel-meeting` is unmanaged.
		{Name: "citadel-meeting", Ports: []int{8207, 8208}},
		// Compose labels pointing OUTSIDE the node services dir -> unmanaged.
		{Name: "elsewhere", Ports: []int{8300}, ConfigFiles: "/opt/other/compose.yml", WorkingDir: "/opt/other"},
	})

	owners := FindPortOwners([]int{8000, 8100, 8207, 8300}, servicesDir)
	byName := map[string]PortOwner{}
	for _, o := range owners {
		byName[o.Name] = o
	}

	if o, ok := byName["citadel-vllm"]; !ok || !o.Managed || o.Service != "vllm" {
		t.Errorf("citadel-vllm = %+v, want managed service vllm", o)
	}
	if o, ok := byName["myproj-bridge-1"]; !ok || !o.Managed || o.Service != "whatsapp" {
		t.Errorf("myproj-bridge-1 = %+v, want managed service whatsapp (label evidence)", o)
	}
	if o, ok := byName["citadel-meeting"]; !ok || o.Managed || o.Service != "" {
		t.Errorf("citadel-meeting = %+v, want unmanaged (not in the manifest)", o)
	}
	if o, ok := byName["elsewhere"]; !ok || o.Managed {
		t.Errorf("elsewhere = %+v, want unmanaged (labels outside the services dir)", o)
	}
}

func TestFindPortOwners_AttributesPortsInsidePublishedRange(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, "node:\n  name: test\nservices: []\n")
	stubPortPublications(t, []containerPublication{
		{Name: "rangey", Ports: ParsePublishedPorts("0.0.0.0:8207-8208->8102-8103/tcp")},
	})

	owners := FindPortOwners([]int{8208}, servicesDir)
	if len(owners) != 1 {
		t.Fatalf("expected 1 owner for 8208 published inside 8207-8208, got %+v", owners)
	}
	if owners[0].Name != "rangey" || len(owners[0].Ports) != 1 || owners[0].Ports[0] != 8208 {
		t.Errorf("owner = %+v, want rangey holding exactly [8208]", owners[0])
	}
}

func TestFormatPortOwners_Suggestions(t *testing.T) {
	got := FormatPortOwners([]PortOwner{
		{Name: "citadel-vllm", Ports: []int{8000}, Managed: true, Service: "vllm"},
		{Name: "citadel-meeting", Ports: []int{8207, 8208}},
		{Name: "odd-managed", Ports: []int{8300}, Managed: true},
	}, "podman")

	for _, want := range []string{
		`"citadel-vllm"`,
		`citadel-managed service "vllm"`,
		"citadel stop vllm",
		`"citadel-meeting"`,
		"unmanaged",
		"podman stop citadel-meeting",
		"podman rm citadel-meeting",
		"podman stop odd-managed",
		"podman rm odd-managed",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("hint missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "docker ") {
		t.Errorf("hint must use the resolved engine (podman), got:\n%s", got)
	}
	if strings.Contains(got, "citadel stop citadel-meeting") {
		t.Errorf("an unmanaged container must not be stopped via citadel, got:\n%s", got)
	}
}

// TestInstallFromManifest_PortConflictNamesUnmanagedOwner is the #1782
// acceptance test: installing `meeting` while a hand-run, unmanaged
// `citadel-meeting` container holds 8207 must name the container, call it
// unmanaged, and suggest the engine stop/rm commands.
func TestInstallFromManifest_PortConflictNamesUnmanagedOwner(t *testing.T) {
	// Hold a real host port so CheckPortConflict sees the conflict.
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Skipf("cannot bind a local port: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	// The manifest lists another service, NOT the module being installed.
	writeNodeManifest(t, dir, `node:
  name: test
services:
  - name: vllm
    compose_file: ./services/vllm.yml
`)
	composePath := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  meeting:\n    image: ghcr.io/x/meeting:latest\n"), 0600); err != nil {
		t.Fatal(err)
	}

	stubPortPublications(t, []containerPublication{
		{Name: "citadel-meeting", Ports: []int{port}},
	})
	manifest := &ServiceManifest{
		Name:  "meeting",
		Ports: []PortMapping{{Host: port, Container: 8102, Protocol: "tcp"}},
	}

	_, err = InstallFromManifest(manifest, composePath, servicesDir, nil, false, true, false, false)
	if err == nil {
		t.Fatal("expected a port-conflict error")
	}
	msg := err.Error()
	for _, want := range []string{
		"port conflict",
		`"citadel-meeting"`,
		"unmanaged",
		"stop citadel-meeting",
		"rm citadel-meeting",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "citadel stop") {
		t.Errorf("an unmanaged owner must not be reported as a citadel service:\n%s", msg)
	}
}

// TestPortConflict_LabelIntoInServicesDirIsUnmanagedWhenNotInManifest covers the
// review round 2 case: an empty manifest, and an owner whose ConfigFiles names
// <servicesDir>/meeting.yml with WorkingDir <servicesDir>. Label evidence alone
// must NOT make it managed when meeting is not in citadel.yaml -- it is a
// hand-run copy indistinguishable from an unmanaged container, and the install
// error must offer the engine stop/rm commands, not `citadel stop`.
func TestPortConflict_LabelIntoInServicesDirIsUnmanagedWhenNotInManifest(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Skipf("cannot bind a local port: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	writeNodeManifest(t, dir, "node:\n  name: test\nservices: []\n")
	manifestCompose := filepath.Join(servicesDir, "meeting.yml")
	if err := os.WriteFile(manifestCompose,
		[]byte("services:\n  meeting:\n    container_name: citadel-meeting\n"), 0600); err != nil {
		t.Fatal(err)
	}
	composePath := filepath.Join(dir, "meeting-source.yml")
	if err := os.WriteFile(composePath,
		[]byte("services:\n  meeting:\n    image: ghcr.io/x/meeting:latest\n"), 0600); err != nil {
		t.Fatal(err)
	}

	stubPortPublications(t, []containerPublication{{
		Name:        "citadel-meeting",
		Ports:       []int{port},
		ConfigFiles: manifestCompose,
		WorkingDir:  servicesDir,
	}})

	owners := FindPortOwners([]int{port}, servicesDir)
	if len(owners) != 1 {
		t.Fatalf("expected 1 owner, got %+v", owners)
	}
	if owners[0].Managed || owners[0].Service != "" {
		t.Errorf("owner = %+v, want unmanaged with no service (meeting not in manifest)", owners[0])
	}

	t.Setenv(RuntimeOverrideEnv, "docker")
	manifest := &ServiceManifest{
		Name:  "meeting",
		Ports: []PortMapping{{Host: port, Container: 8102, Protocol: "tcp"}},
	}
	_, err = InstallFromManifest(manifest, composePath, servicesDir, nil, false, true, false, false)
	if err == nil {
		t.Fatal("expected a port-conflict error")
	}
	msg := err.Error()
	for _, want := range []string{
		"unmanaged",
		"docker stop citadel-meeting",
		"docker rm citadel-meeting",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
	for _, forbidden := range []string{"citadel stop", "citadel-managed"} {
		if strings.Contains(msg, forbidden) {
			t.Errorf("error must not contain %q:\n%s", forbidden, msg)
		}
	}
}

// TestInstallFromManifest_PortConflictManagedOwner checks the other half: an
// owner that IS a manifest service is reported as managed with `citadel stop`.
func TestInstallFromManifest_PortConflictManagedOwner(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Skipf("cannot bind a local port: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	writeNodeManifest(t, dir, `node:
  name: test
services:
  - name: oldtool
    compose_file: ./services/oldtool.yml
`)
	if err := os.WriteFile(filepath.Join(servicesDir, "oldtool.yml"),
		[]byte("services:\n  oldtool:\n    container_name: citadel-oldtool\n"), 0600); err != nil {
		t.Fatal(err)
	}
	composePath := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  newtool:\n    image: ghcr.io/x/new:latest\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stubPortPublications(t, []containerPublication{
		{Name: "citadel-oldtool", Ports: []int{port}},
	})
	manifest := &ServiceManifest{
		Name:  "newtool",
		Ports: []PortMapping{{Host: port, Container: 8080, Protocol: "tcp"}},
	}

	_, err = InstallFromManifest(manifest, composePath, servicesDir, nil, false, true, false, false)
	if err == nil {
		t.Fatal("expected a port-conflict error")
	}
	msg := err.Error()
	if !strings.Contains(msg, `citadel-managed service "oldtool"`) ||
		!strings.Contains(msg, "citadel stop oldtool") {
		t.Errorf("managed owner should be stopped via citadel, got:\n%s", msg)
	}
}
