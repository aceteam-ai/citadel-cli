package catalog

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nodedirhash"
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

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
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

// TestParsePublishedPortSpecs pins the protocol kept by the additive parser:
// the suffix after the container port decides, and a missing suffix is TCP.
func TestParsePublishedPortSpecs(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []PortSpec
	}{
		{name: "udp mapping", in: "0.0.0.0:8207->8207/udp", want: []PortSpec{{Port: 8207, Proto: "udp"}}},
		{name: "tcp mapping", in: "0.0.0.0:8207->8207/tcp", want: []PortSpec{{Port: 8207, Proto: "tcp"}}},
		{name: "no protocol defaults to tcp", in: "0.0.0.0:8207->8207", want: []PortSpec{{Port: 8207, Proto: "tcp"}}},
		{name: "udp range", in: "0.0.0.0:8207-8208->8207-8208/udp", want: []PortSpec{{Port: 8207, Proto: "udp"}, {Port: 8208, Proto: "udp"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParsePublishedPortSpecs(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("ParsePublishedPortSpecs(%q) = %v, want %v", tt.in, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("ParsePublishedPortSpecs(%q) = %v, want %v", tt.in, got, tt.want)
				}
			}
		})
	}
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
		{
			name: "udp bind still reports the host port",
			in:   "listen udp 0.0.0.0:8207: bind: address already in use",
			want: []int{8207},
		},
		{
			name: "image pull line before bind ignores the registry port",
			in:   "pulling 10.0.0.5:5000/img\nBind for 0.0.0.0:8207 failed: port is already allocated",
			want: []int{8207},
		},
		{
			name: "registry image pull ignores its port",
			in:   "Image registry.local:5000/app Pulling\nfailed to bind host port for 0.0.0.0:8207:172.18.0.2:8102/tcp: address already in use",
			want: []int{8207},
		},
		{
			name: "timestamped warning line before bind",
			in:   "time=\"2026-12-06T01:02:03Z\" level=warning\nBind for 0.0.0.0:8207 failed: port is already allocated",
			want: []int{8207},
		},
		{
			name: "unrelated url port is ignored",
			in:   "listen tcp 0.0.0.0:8207: bind: address already in use (see https://docs.example:8443/x)",
			want: []int{8207},
		},
		{
			name: "container-side port is skipped",
			in:   "failed to bind host port for 0.0.0.0:8207:172.18.0.2:8102/tcp: address already in use",
			want: []int{8207},
		},
		{
			name: "bare double-colon host",
			in:   "Bind for :::8207 failed: port is already allocated",
			want: []int{8207},
		},
		{
			name: "bracketed ipv6 loopback",
			in:   "listen tcp [::1]:8207: bind: address already in use",
			want: []int{8207},
		},
		{
			name: "bracketed ipv6 tcp6",
			in:   "listen tcp6 [fd00::1]:8207: bind: address already in use",
			want: []int{8207},
		},
		{
			name: "bracketed ipv6 host in host-port form skips container side",
			in:   "failed to bind host port for [fd00:1234:5678::1]:8207:172.18.0.2:8102/tcp: address already in use",
			want: []int{8207},
		},
		{
			name: "bracketed ipv6 host without for",
			in:   "failed to bind host port [fd00::1]:8207/tcp: address already in use",
			want: []int{8207},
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

// TestHostPortSpecsInComposeError pins the protocol that the spec parser keeps
// for each Docker bind-error shape, including the explicit-udp phrases and the
// container-side /udp suffix.
func TestHostPortSpecsInComposeError(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []PortSpec
	}{
		{
			name: "bind for defaults to tcp",
			in:   "Bind for 0.0.0.0:8207 failed: port is already allocated",
			want: []PortSpec{{Port: 8207, Proto: "tcp"}},
		},
		{
			name: "listen udp is udp",
			in:   "listen udp 0.0.0.0:8207: bind: address already in use",
			want: []PortSpec{{Port: 8207, Proto: "udp"}},
		},
		{
			name: "listen udp6 is udp",
			in:   "listen udp6 [fd00::1]:8207: bind: address already in use",
			want: []PortSpec{{Port: 8207, Proto: "udp"}},
		},
		{
			name: "exposing port UDP is udp",
			in:   "exposing port UDP 0.0.0.0:8207: address already in use",
			want: []PortSpec{{Port: 8207, Proto: "udp"}},
		},
		{
			name: "container-side udp suffix is udp",
			in:   "failed to bind host port for 0.0.0.0:8207:172.18.0.2:8102/udp: address already in use",
			want: []PortSpec{{Port: 8207, Proto: "udp"}},
		},
		{
			name: "container-side tcp suffix is tcp",
			in:   "failed to bind host port for 0.0.0.0:8207:172.18.0.2:8102/tcp: address already in use",
			want: []PortSpec{{Port: 8207, Proto: "tcp"}},
		},
		{
			name: "pull line registry port is ignored",
			in:   "Image registry.local:5000/app Pulling\nfailed to bind host port for 0.0.0.0:8207:172.18.0.2:8102/tcp: address already in use",
			want: []PortSpec{{Port: 8207, Proto: "tcp"}},
		},
		{
			name: "range keeps the protocol of the bind phrase",
			in:   "listen udp 0.0.0.0:8207-8208: bind: address already in use",
			want: []PortSpec{{Port: 8207, Proto: "udp"}, {Port: 8208, Proto: "udp"}},
		},
		{name: "unrelated failure", in: "Error response from daemon: pull access denied", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HostPortSpecsInComposeError(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("HostPortSpecsInComposeError(%q) = %v, want %v", tt.in, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("HostPortSpecsInComposeError(%q) = %v, want %v", tt.in, got, tt.want)
				}
			}
		})
	}
}

func TestParseContainerPublications_JSON(t *testing.T) {
	out := `{"Names":"citadel-vllm","Ports":"0.0.0.0:8207->8102/tcp","Labels":"com.docker.compose.project=services,com.docker.compose.project.config_files=/x/a.yml,/x/b.yml,com.docker.compose.project.working_dir=/x"}` + "\n" +
		`{"Names":"other","Ports":"0.0.0.0:8208->8103/tcp","Labels":{"com.docker.compose.project":"services"}}` + "\n"
	pubs := parseContainerPublications(out)
	if len(pubs) != 2 {
		t.Fatalf("parseContainerPublications = %+v, want 2 rows", pubs)
	}
	first := pubs[0]
	if first.Name != "citadel-vllm" || first.Project != "services" ||
		first.ConfigFiles != "/x/a.yml,/x/b.yml" || first.WorkingDir != "/x" ||
		len(first.Ports) != 1 || first.Ports[0] != 8207 {
		t.Errorf("first publication = %+v, want the config_files value kept intact", first)
	}
	if pubs[1].Name != "other" || pubs[1].Project != "services" {
		t.Errorf("second publication = %+v, want object-form labels decoded", pubs[1])
	}
}

func TestParseContainerPublications_RejectsUnsafeNamesAndLabels(t *testing.T) {
	out := `{"Names":"evil; rm -rf /","Ports":"0.0.0.0:8207->8102/tcp","Labels":""}` + "\n" +
		`{"Names":"ok","Ports":"0.0.0.0:8208->8103/tcp","Labels":"com.docker.compose.project=services\nbad=1"}` + "\n"
	pubs := parseContainerPublications(out)
	// An unsafe name is not dropped (that would hide a holder), but it is never
	// carried: the holder keeps a placeholder that is not a valid container name.
	if len(pubs) != 2 {
		t.Fatalf("parseContainerPublications = %+v, want both rows", pubs)
	}
	if pubs[0].Name != unrepresentableContainerName || validContainerName(pubs[0].Name) {
		t.Errorf("unsafe publication name = %q, want the placeholder", pubs[0].Name)
	}
	if pubs[1].Name != "ok" {
		t.Errorf("publication name = %q, want ok", pubs[1].Name)
	}
	if pubs[1].Project != "" {
		t.Errorf("label containing a newline must be dropped, got Project %q", pubs[1].Project)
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
	writeFile(t, filepath.Join(servicesDir, "vllm.yml"),
		"services:\n  vllm:\n    container_name: citadel-vllm\n")
	// The WhatsApp bridge's real container is <project>-bridge-N, i.e. NOT a
	// manifest-declared container_name -- its generated name needs the
	// config-file label as corroboration.
	writeFile(t, filepath.Join(servicesDir, "whatsapp.yml"),
		"services:\n  bridge:\n    image: ghcr.io/x/bridge:latest\n")

	stubPortPublications(t, []containerPublication{
		// Pinned container_name match under citadel's project -> managed.
		{Name: "citadel-vllm", Ports: []int{8000}, Project: "services"},
		// Compose-generated name plus the config-file label -> managed.
		{Name: "services-bridge-1", Ports: []int{8100}, Project: "services",
			ConfigFiles: filepath.Join(servicesDir, "whatsapp.yml"), WorkingDir: servicesDir},
		// Name-only lookalike: not in the manifest, no project label -> unmanaged.
		// This is the #1782 review case: the module being installed is never in
		// the manifest yet, so a hand-run `citadel-meeting` is unmanaged.
		{Name: "citadel-meeting", Ports: []int{8207, 8208}},
		// Compose labels pointing OUTSIDE the node services dir -> unmanaged.
		{Name: "elsewhere", Ports: []int{8300}, Project: "other",
			ConfigFiles: "/opt/other/compose.yml", WorkingDir: "/opt/other"},
	})

	owners := FindPortOwners([]int{8000, 8100, 8207, 8300}, servicesDir)
	byName := map[string]PortOwner{}
	for _, o := range owners {
		byName[o.Name] = o
	}

	if o, ok := byName["citadel-vllm"]; !ok || !o.Managed || o.Service != "vllm" {
		t.Errorf("citadel-vllm = %+v, want managed service vllm", o)
	}
	if o, ok := byName["services-bridge-1"]; !ok || !o.Managed || o.Service != "whatsapp" {
		t.Errorf("services-bridge-1 = %+v, want managed service whatsapp (generated name + label)", o)
	}
	if o, ok := byName["citadel-meeting"]; !ok || o.Managed || o.Service != "" {
		t.Errorf("citadel-meeting = %+v, want unmanaged (not in the manifest)", o)
	}
	if o, ok := byName["elsewhere"]; !ok || o.Managed {
		t.Errorf("elsewhere = %+v, want unmanaged (labels outside the services dir)", o)
	}
}

// TestFindPortOwners_ProjectLabelRequired covers the P1-b review point: a name
// that equals a manifest service's container_name is NOT enough. The compose
// project label must be exactly citadel's project, so an image-inherited or
// stale label cannot make a foreign container look managed.
func TestFindPortOwners_ProjectLabelRequired(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, `node:
  name: test
services:
  - name: vllm
    compose_file: ./services/vllm.yml
  - name: oldtool
    compose_file: ./services/oldtool.yml
`)
	writeFile(t, filepath.Join(servicesDir, "vllm.yml"),
		"services:\n  vllm:\n    container_name: citadel-vllm\n")
	writeFile(t, filepath.Join(servicesDir, "oldtool.yml"),
		"services:\n  oldtool:\n    container_name: citadel-oldtool\n")

	stubPortPublications(t, []containerPublication{
		// Correct container_name, but no project label -> unmanaged.
		{Name: "citadel-vllm", Ports: []int{8000}},
		// Correct container_name, wrong project -> unmanaged.
		{Name: "citadel-oldtool", Ports: []int{8001}, Project: "other"},
	})

	owners := FindPortOwners([]int{8000, 8001}, servicesDir)
	for _, o := range owners {
		if o.Managed {
			t.Errorf("%s = %+v, want unmanaged without citadel's exact project label", o.Name, o)
		}
	}
}

// TestFindPortOwners_NodedirProjectMustMatch covers the exact citadel-nodedir-
// hash check: a different override dir's project is not this node's.
func TestFindPortOwners_NodedirProjectMustMatch(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, `node:
  name: test
services:
  - name: vllm
    compose_file: ./services/vllm.yml
`)
	writeFile(t, filepath.Join(servicesDir, "vllm.yml"),
		"services:\n  vllm:\n    container_name: citadel-vllm\n")

	t.Setenv("CITADEL_NODE_DIR", configDir)
	wrongProject := "citadel-nodedir-" + nodedirhash.NodeDirHash(t.TempDir())
	stubPortPublications(t, []containerPublication{
		{Name: "citadel-vllm", Ports: []int{8000}, Project: wrongProject},
	})
	owners := FindPortOwners([]int{8000}, servicesDir)
	if len(owners) != 1 || owners[0].Managed {
		t.Fatalf("owner = %+v, want unmanaged (foreign nodedir hash)", owners)
	}

	// Sanity: the correct override project IS accepted.
	stubPortPublications(t, []containerPublication{
		{Name: "citadel-vllm", Ports: []int{8000}, Project: "citadel-nodedir-" + nodedirhash.NodeDirHash(configDir)},
	})
	owners = FindPortOwners([]int{8000}, servicesDir)
	if len(owners) != 1 || !owners[0].Managed || owners[0].Service != "vllm" {
		t.Fatalf("owner = %+v, want managed vllm under this node's override project", owners)
	}
}

// TestFindPortOwners_CitadelServiceNameFallback covers matchesContainer's
// citadel-<service> fallback for a manifest service with no pinned
// container_name, and the wrong-project half.
func TestFindPortOwners_CitadelServiceNameFallback(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, `node:
  name: test
services:
  - name: legacy
    compose_file: ./services/legacy.yml
`)
	writeFile(t, filepath.Join(servicesDir, "legacy.yml"),
		"services:\n  legacy:\n    image: ghcr.io/x/legacy:latest\n")

	stubPortPublications(t, []containerPublication{
		{Name: "citadel-legacy", Ports: []int{8000}, Project: "services"},
		// Right project, citadel-ish suffix, but not the manifest service's
		// self-named container: the fallback must not accept any name.
		{Name: "other-legacy", Ports: []int{8001}, Project: "services"},
	})
	owners := FindPortOwners([]int{8000, 8001}, servicesDir)
	byName := map[string]PortOwner{}
	for _, o := range owners {
		byName[o.Name] = o
	}
	if o, ok := byName["citadel-legacy"]; !ok || !o.Managed || o.Service != "legacy" {
		t.Fatalf("owner = %+v, want managed legacy via citadel-<service> fallback", o)
	}
	if o, ok := byName["other-legacy"]; !ok || o.Managed || o.Service != "" {
		t.Fatalf("owner = %+v, want unmanaged (fallback must not accept any name)", o)
	}

	stubPortPublications(t, []containerPublication{
		{Name: "citadel-legacy", Ports: []int{8000}, Project: "other"},
	})
	owners = FindPortOwners([]int{8000}, servicesDir)
	if len(owners) != 1 || owners[0].Managed {
		t.Fatalf("owner = %+v, want unmanaged under the wrong project", owners)
	}
}

// TestFindPortOwners_GeneratedNameNeedsConfigFiles pins that compose's
// generated <project>-<service>-N name is not enough on its own: without the
// config-file label pointing at the manifest service's compose file it stays
// unmanaged.
func TestFindPortOwners_GeneratedNameNeedsConfigFiles(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, `node:
  name: test
services:
  - name: whatsapp
    compose_file: ./services/whatsapp.yml
`)
	writeFile(t, filepath.Join(servicesDir, "whatsapp.yml"),
		"services:\n  bridge:\n    image: ghcr.io/x/bridge:latest\n")

	stubPortPublications(t, []containerPublication{
		{Name: "services-bridge-1", Ports: []int{8100}, Project: "services"},
	})
	owners := FindPortOwners([]int{8100}, servicesDir)
	if len(owners) != 1 || owners[0].Managed {
		t.Fatalf("owner = %+v, want unmanaged without the config-file label", owners)
	}
}

// TestFindPortOwners_ImageInheritedLabelIsUnmanaged covers the case where a
// container inherited a matching project + config-file label from its image but
// its name is not citadel's naming for that service.
func TestFindPortOwners_ImageInheritedLabelIsUnmanaged(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, `node:
  name: test
services:
  - name: vllm
    compose_file: ./services/vllm.yml
`)
	composePath := filepath.Join(servicesDir, "vllm.yml")
	writeFile(t, composePath, "services:\n  vllm:\n    container_name: citadel-vllm\n")

	stubPortPublications(t, []containerPublication{
		{Name: "foreign-vllm", Ports: []int{8000}, Project: "services",
			ConfigFiles: composePath, WorkingDir: servicesDir},
	})
	owners := FindPortOwners([]int{8000}, servicesDir)
	if len(owners) != 1 || owners[0].Managed {
		t.Fatalf("owner = %+v, want unmanaged (label inherited, name not citadel's)", owners)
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
		"podman stop 'citadel-meeting'",
		"podman rm 'citadel-meeting'",
		"podman stop 'odd-managed'",
		"podman rm 'odd-managed'",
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

func TestFormatPortOwners_OmitsCommandForUnsafeName(t *testing.T) {
	got := FormatPortOwners([]PortOwner{
		{Name: "evil; rm -rf /", Ports: []int{8207}},
	}, "docker")
	if strings.Contains(got, "docker stop") || strings.Contains(got, "docker rm") {
		t.Errorf("must not render a shell command for an out-of-charset name:\n%s", got)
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
	writeFile(t, composePath, "services:\n  meeting:\n    image: ghcr.io/x/meeting:latest\n")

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
		"stop 'citadel-meeting'",
		"rm 'citadel-meeting'",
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
// <servicesDir>/meeting.yml with WorkingDir <servicesDir> but which carries no
// citadel project label. Label evidence alone must NOT make it managed when
// meeting is not in citadel.yaml -- it is a hand-run copy indistinguishable from
// an unmanaged container, and the install error must offer the engine stop/rm
// commands, not `citadel stop`.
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
	writeFile(t, manifestCompose, "services:\n  meeting:\n    container_name: citadel-meeting\n")
	composePath := filepath.Join(dir, "meeting-source.yml")
	writeFile(t, composePath, "services:\n  meeting:\n    image: ghcr.io/x/meeting:latest\n")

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
		"docker stop 'citadel-meeting'",
		"docker rm 'citadel-meeting'",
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
// owner that IS a manifest service under citadel's exact compose project is
// reported as managed with `citadel stop`.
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
	writeFile(t, filepath.Join(servicesDir, "oldtool.yml"),
		"services:\n  oldtool:\n    container_name: citadel-oldtool\n")
	composePath := filepath.Join(dir, "compose.yml")
	writeFile(t, composePath, "services:\n  newtool:\n    image: ghcr.io/x/new:latest\n")
	stubPortPublications(t, []containerPublication{
		{Name: "citadel-oldtool", Ports: []int{port}, Project: "services"},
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

// TestPortConflictHint_NamesOnlyConflictingPortOwner is the round-3 review
// test: a compose-up output that mentions a registry port in an image-pull line
// and a real bind conflict on 8207 must produce a hint naming only the 8207
// holder, not the container that happens to publish 5000.
func TestPortConflictHint_NamesOnlyConflictingPortOwner(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, "node:\n  name: test\nservices: []\n")

	stubPortPublications(t, []containerPublication{
		{Name: "registry-holder", Ports: ParsePublishedPorts("0.0.0.0:5000->5000/tcp")},
		{Name: "meeting-holder", Ports: ParsePublishedPorts("0.0.0.0:8207->8102/tcp")},
	})

	output := "Image registry.local:5000/app Pulling\n" +
		"failed to bind host port for 0.0.0.0:8207:172.18.0.2:8102/tcp: address already in use"
	ports := HostPortsInComposeError(output)
	if len(ports) != 1 || ports[0] != 8207 {
		t.Fatalf("HostPortsInComposeError = %v, want exactly [8207]", ports)
	}
	hint := PortConflictHint(ports, servicesDir, "docker")
	if !strings.Contains(hint, "meeting-holder") {
		t.Errorf("hint must name the 8207 holder:\n%s", hint)
	}
	if strings.Contains(hint, "registry-holder") {
		t.Errorf("hint must not name the 5000 registry holder:\n%s", hint)
	}
}

// TestPortConflictHintFor_ProtocolAware pins the P3 review point: an owner
// publishing the port on the other protocol must not be named, and the UDP
// holder must be named for every UDP bind shape.
func TestPortConflictHintFor_ProtocolAware(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, "node:\n  name: test\nservices: []\n")

	udpPubs := []containerPublication{{
		Name:  "udp-holder",
		Ports: []int{8207},
		Specs: ParsePublishedPortSpecs("0.0.0.0:8207->8207/udp"),
	}}
	tcpPubs := []containerPublication{{
		Name:  "tcp-holder",
		Ports: []int{8207},
		Specs: ParsePublishedPortSpecs("0.0.0.0:8207->8207/tcp"),
	}}

	cases := []struct {
		name    string
		output  string
		pubs    []containerPublication
		want    string
		mustNot string
	}{
		{
			name:    "udp holder not blamed for tcp bind",
			output:  "Bind for 0.0.0.0:8207 failed: port is already allocated",
			pubs:    udpPubs,
			mustNot: "udp-holder",
		},
		{
			name:   "udp holder blamed for listen udp",
			output: "listen udp 0.0.0.0:8207: bind: address already in use",
			pubs:   udpPubs,
			want:   "udp-holder",
		},
		{
			name:   "tcp holder blamed for tcp bind",
			output: "Bind for 0.0.0.0:8207 failed: port is already allocated",
			pubs:   tcpPubs,
			want:   "tcp-holder",
		},
		{
			name:    "tcp holder not blamed for listen udp",
			output:  "listen udp 0.0.0.0:8207: bind: address already in use",
			pubs:    tcpPubs,
			mustNot: "tcp-holder",
		},
		{
			name:   "udp holder blamed for container-side udp bind",
			output: "failed to bind host port for 0.0.0.0:8207:172.18.0.2:8102/udp: address already in use",
			pubs:   udpPubs,
			want:   "udp-holder",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			stubPortPublications(t, tt.pubs)
			specs := HostPortSpecsInComposeError(tt.output)
			if len(specs) != 1 || specs[0].Port != 8207 {
				t.Fatalf("HostPortSpecsInComposeError(%q) = %v, want one 8207 spec", tt.output, specs)
			}
			hint := PortConflictHintFor(specs, servicesDir, "docker")
			if tt.want != "" && !strings.Contains(hint, tt.want) {
				t.Errorf("hint must name %q:\n%s", tt.want, hint)
			}
			if tt.mustNot != "" && strings.Contains(hint, tt.mustNot) {
				t.Errorf("hint must not name %q (wrong protocol):\n%s", tt.mustNot, hint)
			}
		})
	}
}

// TestParseContainerPublications_JSONProtocolSpecs pins the protocol that the
// ps JSON decoding keeps in the additive Specs field: the /udp suffix after
// the container port survives, and a /tcp suffix stays tcp.
func TestParseContainerPublications_JSONProtocolSpecs(t *testing.T) {
	out := `{"Names":"udp-holder","Ports":"0.0.0.0:8207->8207/udp","Labels":""}` + "\n" +
		`{"Names":"tcp-holder","Ports":"0.0.0.0:8207->8207/tcp","Labels":""}`
	pubs := parseContainerPublications(out)
	if len(pubs) != 2 {
		t.Fatalf("parseContainerPublications = %+v, want 2 rows", pubs)
	}
	want := map[string][]PortSpec{
		"udp-holder": {{Port: 8207, Proto: "udp"}},
		"tcp-holder": {{Port: 8207, Proto: "tcp"}},
	}
	for _, pub := range pubs {
		expect, ok := want[pub.Name]
		if !ok {
			t.Fatalf("unexpected publication %+v", pub)
		}
		if len(pub.Specs) != len(expect) {
			t.Errorf("%s Specs = %v, want exactly %v", pub.Name, pub.Specs, expect)
			continue
		}
		for i := range expect {
			if pub.Specs[i] != expect[i] {
				t.Errorf("%s Specs = %v, want exactly %v", pub.Name, pub.Specs, expect)
			}
		}
	}
}

// TestPortConflictHintFor_ParseToHintProtocol builds the stubbed publications
// from JSON ps lines (not hand-built Specs) and checks that the protocol kept
// by parseContainerPublications decides which holder a hint names. Removing the
// Specs assignment from parseContainerPublications makes the UDP holder look
// TCP and fails the first assertion.
func TestPortConflictHintFor_ParseToHintProtocol(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, "node:\n  name: test\nservices: []\n")

	ps := `{"Names":"udp-holder","Ports":"0.0.0.0:8207->8207/udp","Labels":""}` + "\n" +
		`{"Names":"tcp-holder","Ports":"0.0.0.0:8208->8208/tcp","Labels":""}`
	stubPortPublications(t, parseContainerPublications(ps))

	tcpSpecs := HostPortSpecsInComposeError("Bind for 0.0.0.0:8207 failed: port is already allocated")
	if hint := PortConflictHintFor(tcpSpecs, servicesDir, "docker"); strings.Contains(hint, "udp-holder") {
		t.Errorf("a tcp bind conflict must not name the udp holder:\n%s", hint)
	}

	udpSpecs := HostPortSpecsInComposeError("listen udp 0.0.0.0:8207: bind: address already in use")
	if hint := PortConflictHintFor(udpSpecs, servicesDir, "docker"); !strings.Contains(hint, "udp-holder") {
		t.Errorf("a udp bind conflict must name the udp holder:\n%s", hint)
	}
}

// TestPortConflictError_ProtocolAware exercises the install-path error directly
// with publications parsed from JSON ps lines. It fails if portConflictError
// falls back to the protocol-blind PortConflictHint, which would blame the UDP
// holder for a TCP install.
func TestPortConflictError_ProtocolAware(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, "node:\n  name: test\nservices: []\n")

	ps := `{"Names":"udp-holder","Ports":"0.0.0.0:8207->8207/udp","Labels":""}`
	stubPortPublications(t, parseContainerPublications(ps))

	tcpErr := portConflictError([]PortSpec{{Port: 8207, Proto: "tcp"}}, servicesDir)
	if strings.Contains(tcpErr.Error(), "udp-holder") {
		t.Errorf("a tcp install conflict must not name the udp holder:\n%s", tcpErr.Error())
	}

	udpErr := portConflictError([]PortSpec{{Port: 8207, Proto: "udp"}}, servicesDir)
	if !strings.Contains(udpErr.Error(), "udp-holder") {
		t.Errorf("a udp install conflict must name the udp holder:\n%s", udpErr.Error())
	}
}

// TestPortMappingProto pins the catalog mapping protocol normalization used by
// the install path: only an explicit udp (case-insensitive) is UDP.
func TestPortMappingProto(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "udp", want: "udp"},
		{in: "UDP", want: "udp"},
		{in: "", want: "tcp"},
		{in: "tcp", want: "tcp"},
	}
	for _, tt := range tests {
		if got := portMappingProto(tt.in); got != tt.want {
			t.Errorf("portMappingProto(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
