package catalog

import (
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Engine wording these fixtures are grounded in. Each line was read from the
// pinned commit, not recalled.
//
// Docker (moby/moby @ eb823aeb5a00):
//   - daemon/libnetwork/portallocator/portallocator.go:34 formats
//     "Bind for %s:%d failed: port is already allocated". The error is returned
//     from RequestPortsInRange (line 220), whose port maps are keyed per
//     protocol (line 117 has a "udp" map), so a UDP collision produces this
//     SAME text: the message names no protocol.
//   - daemon/libnetwork/portallocator/osallocator_linux.go:222 formats
//     "failed to bind host port %s/%s: %w" (address, protocol), so a UDP bind
//     failure reads "failed to bind host port 0.0.0.0:8207/udp: ...".
//
// Podman (containers/podman @ c7e386123d48):
//   - vendor/go.podman.io/common/libnetwork/slirp4netns/slirp4netns.go:171
//     returns "rootlessport " + the rootlessport child's stdout, which is
//     RootlessKit's error.
//   - RootlessKit (rootless-containers/rootlesskit @ d41b7af782b2)
//     pkg/port/builtin/parent/udp/udp.go:20 returns the net.ListenUDP error
//     for the spec's protocol ("udp", or "udp4"/"udp6" when the host IP is a
//     wildcard) and host IP (empty when the publish names none). That is Go's
//     "listen udp4 0.0.0.0:8207: bind: address already in use" form.
//   - test/system/500-networking.bats:79 notes that the text differs between
//     root and rootless and only matches "<port>.*ddress already in use".
const (
	dockerBindForText = "Error response from daemon: Bind for 0.0.0.0:8207 failed: port is already allocated"
	dockerUDPBindText = "Error response from daemon: failed to bind host port 0.0.0.0:8207/udp: address already in use"
	dockerUDP6BindTxt = "Error response from daemon: failed to bind host port [::]:8207/udp: address already in use"
	podmanUDP4Text    = "Error: rootlessport listen udp4 0.0.0.0:8207: bind: address already in use"
	podmanUDPNoIPText = "Error: rootlessport listen udp :8207: bind: address already in use"
	podmanTCPNoIPText = "Error: rootlessport listen tcp :8207: bind: address already in use"
)

func TestHostPortSpecsInComposeError_UDPWording(t *testing.T) {
	udp := []PortSpec{{Port: 8207, Proto: "udp"}}
	tcp := []PortSpec{{Port: 8207, Proto: "tcp"}}
	tests := []struct {
		name string
		in   string
		want []PortSpec
	}{
		{"docker os-level bind names udp", dockerUDPBindText, udp},
		{"docker os-level bind ipv6 wildcard names udp", dockerUDP6BindTxt, udp},
		{"podman rootless udp4 wildcard", podmanUDP4Text, udp},
		{"podman rootless udp, no host ip", podmanUDPNoIPText, udp},
		{"podman rootless tcp, no host ip", podmanTCPNoIPText, tcp},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HostPortSpecsInComposeError(tt.in)
			if len(got) != len(tt.want) || got[0] != tt.want[0] {
				t.Fatalf("HostPortSpecsInComposeError(%q) = %v, want %v", tt.in, got, tt.want)
			}
			if ports := HostPortsInComposeError(tt.in); len(ports) != 1 || ports[0] != 8207 {
				t.Errorf("HostPortsInComposeError(%q) = %v, want [8207]", tt.in, ports)
			}
		})
	}
}

// TestHostPortSpecsInComposeErrorFor_BindForTakesProtocolFromCompose pins the
// protocol-less Docker wording: it is TCP with no evidence (unchanged), and the
// protocol the failing compose publishes when there is some.
func TestHostPortSpecsInComposeErrorFor_BindForTakesProtocolFromCompose(t *testing.T) {
	udp := PortSpec{Port: 8207, Proto: "udp"}
	tcp := PortSpec{Port: 8207, Proto: "tcp"}
	tests := []struct {
		name      string
		published []PortSpec
		want      []PortSpec
	}{
		{"no compose evidence stays tcp", nil, []PortSpec{tcp}},
		{"unrelated published port stays tcp", []PortSpec{{Port: 9000, Proto: "udp"}}, []PortSpec{tcp}},
		{"udp-only publish is a udp conflict", []PortSpec{udp}, []PortSpec{udp}},
		{"tcp-only publish stays tcp", []PortSpec{tcp}, []PortSpec{tcp}},
		{"both protocols published reports both", []PortSpec{udp, tcp}, []PortSpec{tcp, udp}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HostPortSpecsInComposeErrorFor(dockerBindForText, tt.published)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}

	// Text that names its protocol is never overridden by the compose.
	got := HostPortSpecsInComposeErrorFor(podmanTCPNoIPText, []PortSpec{udp})
	if len(got) != 1 || got[0] != tcp {
		t.Errorf("explicit tcp wording was overridden: %v", got)
	}
	got = HostPortSpecsInComposeErrorFor(dockerUDPBindText, []PortSpec{tcp})
	if len(got) != 1 || got[0] != udp {
		t.Errorf("explicit udp wording was overridden: %v", got)
	}
}

// TestPortConflictHint_BindForNamesUDPHolder is the holder-naming half: the same
// protocol-less Docker text names the UDP holder when the compose publishes UDP,
// and still does not blame it for a TCP-only compose.
func TestPortConflictHint_BindForNamesUDPHolder(t *testing.T) {
	configDir := t.TempDir()
	servicesDir := filepath.Join(configDir, "services")
	writeNodeManifest(t, configDir, "node:\n  name: test\nservices: []\n")
	stubPortPublications(t, parseContainerPublications(
		`{"Names":"udp-holder","Ports":"0.0.0.0:8207->8207/udp","Labels":""}`))

	udpSpecs := HostPortSpecsInComposeErrorFor(dockerBindForText, []PortSpec{{Port: 8207, Proto: "udp"}})
	if hint := PortConflictHintFor(udpSpecs, servicesDir, "docker"); !strings.Contains(hint, "udp-holder") {
		t.Errorf("a udp publish colliding on Bind for must name the udp holder:\n%s", hint)
	}

	tcpSpecs := HostPortSpecsInComposeErrorFor(dockerBindForText, nil)
	if hint := PortConflictHintFor(tcpSpecs, servicesDir, "docker"); strings.Contains(hint, "udp-holder") {
		t.Errorf("a tcp conflict must not name the udp holder:\n%s", hint)
	}
}

func TestComposePublishedSpecs(t *testing.T) {
	compose := `services:
  app:
    ports:
      - "8207:8102"
      - "8208:8102/udp"
      - "127.0.0.1:8209:8102/udp"
      - "[::1]:8210:8102/udp"
      - 8211:8102/udp
      - "${PORT:-8212}:8102/udp"
      - "8213-8214:8213-8214/udp"
      - "8102"
      - "8215:8102/sctp"
      - target: 8102
        published: 8216
        protocol: udp
      - target: 8102
        published: "8217"
  other:
    image: x
`
	want := []PortSpec{
		{8207, "tcp"}, {8208, "udp"}, {8209, "udp"}, {8210, "udp"}, {8211, "udp"},
		{8216, "udp"}, {8217, "tcp"},
	}
	got := ComposePublishedSpecs(compose)
	if len(got) != len(want) {
		t.Fatalf("ComposePublishedSpecs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ComposePublishedSpecs = %v, want %v", got, want)
			break
		}
	}
	if got := ComposePublishedSpecs("not: [valid"); got != nil {
		t.Errorf("unparseable compose = %v, want nil", got)
	}
}

// holdUDP binds an ephemeral UDP port and returns it. The port stays held until
// the test ends.
func holdUDP(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Skipf("cannot bind a local udp port: %v", err)
	}
	t.Cleanup(func() { pc.Close() })
	return pc.LocalAddr().(*net.UDPAddr).Port
}

func TestCheckPortConflictProto(t *testing.T) {
	udpPort := holdUDP(t)
	if !CheckPortConflictProto(udpPort, "udp") || !CheckPortConflictProto(udpPort, "UDP") {
		t.Errorf("a held udp port must conflict on udp")
	}

	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Skipf("cannot bind a local tcp port: %v", err)
	}
	defer ln.Close()
	tcpPort := ln.Addr().(*net.TCPAddr).Port
	for _, proto := range []string{"tcp", "", "TCP"} {
		if !CheckPortConflictProto(tcpPort, proto) {
			t.Errorf("a held tcp port must conflict on proto %q", proto)
		}
	}
	// TCP semantics are exactly CheckPortConflict's, whatever else holds the port.
	if got, want := CheckPortConflictProto(udpPort, "tcp"), CheckPortConflict(udpPort); got != want {
		t.Errorf("tcp check on %d = %v, CheckPortConflict = %v", udpPort, got, want)
	}

	// A released UDP port is free again.
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Skipf("cannot bind a local udp port: %v", err)
	}
	released := pc.LocalAddr().(*net.UDPAddr).Port
	if !CheckPortConflictProto(released, "udp") {
		t.Errorf("a held udp port must conflict")
	}
	pc.Close()
	if CheckPortConflictProto(released, "udp") {
		t.Errorf("a released udp port must not conflict")
	}
}

// TestInstallFromManifest_UDPPortConflictNamesHolder is the acceptance test: a
// UDP host port held by a container is refused BEFORE start and the container is
// named, whether the manifest or only the compose declares the UDP publish.
func TestInstallFromManifest_UDPPortConflictNamesHolder(t *testing.T) {
	port := holdUDP(t)

	cases := []struct {
		name     string
		manifest ServiceManifest
		compose  string
	}{
		{
			name:     "manifest declares the udp mapping",
			manifest: ServiceManifest{Name: "voip", Ports: []PortMapping{{Host: port, Container: 5060, Protocol: "udp"}}},
			compose:  "services:\n  voip:\n    image: ghcr.io/x/voip:latest\n",
		},
		{
			name:     "only the compose publishes udp",
			manifest: ServiceManifest{Name: "voip"},
			compose: "services:\n  voip:\n    image: ghcr.io/x/voip:latest\n    ports:\n      - \"" +
				strconv.Itoa(port) + ":5060/udp\"\n",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			servicesDir := filepath.Join(dir, "services")
			writeNodeManifest(t, dir, "node:\n  name: test\nservices: []\n")
			composePath := filepath.Join(dir, "compose.yml")
			writeFile(t, composePath, tt.compose)
			stubPortPublications(t, parseContainerPublications(
				`{"Names":"udp-holder","Ports":"0.0.0.0:`+strconv.Itoa(port)+`->5060/udp","Labels":""}`))

			manifest := tt.manifest
			_, err := InstallFromManifest(&manifest, composePath, servicesDir, nil, false, true, false, false)
			if err == nil {
				t.Fatal("expected a udp port-conflict error before start")
			}
			msg := err.Error()
			for _, want := range []string{"port conflict", strconv.Itoa(port), `"udp-holder"`, "unmanaged"} {
				if !strings.Contains(msg, want) {
					t.Errorf("error missing %q:\n%s", want, msg)
				}
			}
		})
	}
}

// TestInstallFromManifest_TCPPortConflictUnchangedByUDPCheck keeps the TCP path
// as it was: a TCP mapping on a held TCP port still conflicts and names the
// holder, and a UDP-only holder of the same number is not blamed for it.
func TestInstallFromManifest_TCPPortConflictUnchangedByUDPCheck(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Skipf("cannot bind a local port: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	writeNodeManifest(t, dir, "node:\n  name: test\nservices: []\n")
	composePath := filepath.Join(dir, "compose.yml")
	writeFile(t, composePath, "services:\n  web:\n    image: ghcr.io/x/web:latest\n")
	stubPortPublications(t, parseContainerPublications(
		`{"Names":"tcp-holder","Ports":"0.0.0.0:`+strconv.Itoa(port)+`->80/tcp","Labels":""}`+"\n"+
			`{"Names":"udp-holder","Ports":"0.0.0.0:`+strconv.Itoa(port)+`->80/udp","Labels":""}`))

	manifest := &ServiceManifest{Name: "web", Ports: []PortMapping{{Host: port, Container: 80, Protocol: "tcp"}}}
	_, err = InstallFromManifest(manifest, composePath, servicesDir, nil, false, true, false, false)
	if err == nil {
		t.Fatal("expected a tcp port-conflict error")
	}
	msg := err.Error()
	if !strings.Contains(msg, `"tcp-holder"`) {
		t.Errorf("tcp conflict must name the tcp holder:\n%s", msg)
	}
	if strings.Contains(msg, "udp-holder") {
		t.Errorf("tcp conflict must not name the udp holder:\n%s", msg)
	}
}
