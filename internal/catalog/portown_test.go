package catalog

import (
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func holdTCP(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Skipf("cannot bind a local tcp port: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// updateFixture is an installed, running module "voip" that publishes one TCP
// and one UDP host port, plus the new version's compose to update to.
type updateFixture struct {
	servicesDir string
	composePath string
	manifest    *ServiceManifest
	tcp, udp    int
}

func newUpdateFixture(t *testing.T) updateFixture {
	t.Helper()
	f := updateFixture{tcp: holdTCP(t), udp: holdUDP(t)}
	dir := t.TempDir()
	f.servicesDir = filepath.Join(dir, "services")
	writeNodeManifest(t, dir, "node:\n  name: test\nservices:\n  - name: voip\n    compose_file: ./services/voip.yml\n")
	// The installed (old) compose names the running container.
	writeFile(t, filepath.Join(f.servicesDir, "voip.yml"),
		"services:\n  voip:\n    image: ghcr.io/x/voip:1\n    container_name: citadel-voip\n")
	f.composePath = filepath.Join(dir, "compose.yml")
	writeFile(t, f.composePath,
		"services:\n  voip:\n    image: ghcr.io/x/voip:2\n    container_name: citadel-voip\n")
	f.manifest = &ServiceManifest{Name: "voip", Ports: []PortMapping{
		{Host: f.tcp, Container: 8080, Protocol: "tcp"},
		{Host: f.udp, Container: 5060, Protocol: "udp"},
	}}
	return f
}

func (f updateFixture) specs() []PortSpec {
	return []PortSpec{{Port: f.tcp, Proto: "tcp"}, {Port: f.udp, Proto: "udp"}}
}

func (f updateFixture) update(t *testing.T, update bool) error {
	t.Helper()
	_, err := InstallFromManifestWithOptions(f.manifest, f.composePath, f.servicesDir, nil, false, true, false, false,
		InstallOptions{UpdateInPlace: update})
	return err
}

// stubEngine fakes the container engine: pubs is both the running-container
// listing and the all-containers inventory, and the name exists whenever any
// container carries it.
func stubEngine(t *testing.T, pubs []containerPublication) {
	t.Helper()
	stubPortPublications(t, pubs)
	prevInv, prevName := containerInventoryFn, containerNameConflictFn
	containerInventoryFn = func() []containerPublication { return pubs }
	containerNameConflictFn = func(name string) bool {
		for _, p := range pubs {
			if p.Name == name {
				return true
			}
		}
		return false
	}
	t.Cleanup(func() { containerInventoryFn, containerNameConflictFn = prevInv, prevName })
}

func TestUpdateInPlace_OwnTCPAndUDPPortsDoNotConflict(t *testing.T) {
	f := newUpdateFixture(t)
	stubEngine(t, []containerPublication{{
		Name: "citadel-voip", Project: "services", Specs: f.specs(),
	}})

	// A fresh install still sees the running container as a conflict...
	if err := f.update(t, false); err == nil || !strings.Contains(err.Error(), "port conflict") {
		t.Fatalf("a plain install must still refuse; got %v", err)
	}
	// ...but updating that module in place does not.
	if err := f.update(t, true); err != nil {
		t.Fatalf("update of a running module was refused by its own container: %v", err)
	}
}

func TestUpdateInPlace_ForeignHolderStillRefusedAndNamed(t *testing.T) {
	cases := []struct {
		name string
		pubs func(f updateFixture) []containerPublication
		want []string // each must appear in the error
		not  []string
	}{
		{
			name: "foreign container holds the tcp port, own holds udp",
			pubs: func(f updateFixture) []containerPublication {
				return []containerPublication{
					{Name: "citadel-voip", Project: "services", Specs: []PortSpec{{f.udp, "udp"}}},
					{Name: "intruder", Project: "other", Specs: []PortSpec{{f.tcp, "tcp"}}},
				}
			},
			want: []string{"port conflict", `"intruder"`},
			not:  []string{`"citadel-voip"`},
		},
		{
			name: "foreign container also publishes the udp port",
			pubs: func(f updateFixture) []containerPublication {
				return []containerPublication{
					{Name: "citadel-voip", Project: "services", Specs: f.specs()},
					{Name: "intruder", Project: "other", Specs: []PortSpec{{f.udp, "udp"}}},
				}
			},
			want: []string{"port conflict", `"intruder"`},
		},
		{
			// Name alone is not ownership: the engine's project label decides.
			name: "lookalike name under another compose project",
			pubs: func(f updateFixture) []containerPublication {
				return []containerPublication{
					{Name: "citadel-voip", Project: "handrun", Specs: f.specs()},
				}
			},
			want: []string{"port conflict", `"citadel-voip"`, "unmanaged"},
		},
		{
			name: "right project, name that is not this module's",
			pubs: func(f updateFixture) []containerPublication {
				return []containerPublication{
					{Name: "citadel-voip-extra", Project: "services", Specs: f.specs()},
				}
			},
			want: []string{"port conflict", `"citadel-voip-extra"`},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			stubEngine(t, tt.pubs(f))
			err := f.update(t, true)
			if err == nil {
				t.Fatal("expected a refusal")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error missing %q:\n%s", w, err)
				}
			}
			for _, w := range tt.not {
				if strings.Contains(err.Error(), w) {
					t.Errorf("error must not contain %q:\n%s", w, err)
				}
			}
		})
	}
}

// A port the engine does not attribute to the module (a host process holds it)
// is never excluded just because the module is updating.
func TestUpdateInPlace_PortNoContainerReportsStillRefused(t *testing.T) {
	f := newUpdateFixture(t)
	stubEngine(t, []containerPublication{{
		Name: "citadel-voip", Project: "services", Specs: []PortSpec{{f.udp, "udp"}},
	}})
	err := f.update(t, true)
	if err == nil || !strings.Contains(err.Error(), "port conflict") {
		t.Fatalf("a tcp port no container accounts for must be refused; got %v", err)
	}
}

// The container-name check is waived only for the module's own container.
func TestUpdateInPlace_ContainerNameOwnership(t *testing.T) {
	f := newUpdateFixture(t)
	// Free the ports so only the name check is in play.
	f.manifest.Ports = nil

	stubEngine(t, []containerPublication{{Name: "citadel-voip", Project: "services"}})
	if err := f.update(t, true); err != nil {
		t.Fatalf("own container name refused on update: %v", err)
	}
	if err := f.update(t, false); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("plain install must still refuse a taken name; got %v", err)
	}

	stubEngine(t, []containerPublication{{Name: "citadel-voip", Project: "handrun"}})
	if err := f.update(t, true); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("a foreign container with the name must be refused; got %v", err)
	}
}
