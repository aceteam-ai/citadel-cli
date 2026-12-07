package catalog

import (
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// A foreign container whose name is not lowercase is still a holder. The
// engine allows uppercase in a container name; skipping such a name made the
// holder invisible to the "every publisher is own" rule (#2337).
func TestFindPortOwners_MixedCaseHolderIsSeen(t *testing.T) {
	configDir := t.TempDir()
	writeNodeManifest(t, configDir, "node:\n  name: test\nservices: []\n")
	stubPortPublications(t, []containerPublication{
		{Name: "Hand-Run_App", Specs: []PortSpec{{Port: 8207, Proto: "tcp"}}, Ports: []int{8207}},
	})
	owners := FindPortOwners([]int{8207}, filepath.Join(configDir, "services"))
	if len(owners) != 1 || owners[0].Name != "Hand-Run_App" || owners[0].Managed {
		t.Fatalf("owners = %+v, want the mixed-case container as an unmanaged holder", owners)
	}
	hint := FormatPortOwners(owners, "docker")
	if !strings.Contains(hint, "'Hand-Run_App'") {
		t.Errorf("hint = %q, want a quoted stop command for the mixed-case name", hint)
	}
}

func TestUpdateInPlace_MixedCaseForeignHolderRefused(t *testing.T) {
	f := newUpdateFixture(t)
	stubEngine(t, []containerPublication{
		{Name: "citadel-voip", Project: "services", Specs: f.specs()},
		{Name: "Intruder", Project: "other", Specs: []PortSpec{{f.tcp, "tcp"}}},
	})
	err := f.update(t, true)
	if err == nil || !strings.Contains(err.Error(), "port conflict") || !strings.Contains(err.Error(), `"Intruder"`) {
		t.Fatalf("update = %v, want a port conflict naming the mixed-case foreign holder", err)
	}
}

// A holder whose name is outside even the engine charset is kept as an
// unmanaged holder under a placeholder, never skipped and never quoted into a
// command.
func TestUpdateInPlace_UnrepresentableNameStillRefuses(t *testing.T) {
	f := newUpdateFixture(t)
	pubs := parseContainerPublications(`{"Names":"evil; rm -rf /","Ports":"0.0.0.0:` +
		itoa(f.tcp) + `->8080/tcp","Labels":""}` + "\n")
	pubs = append(pubs, containerPublication{Name: "citadel-voip", Project: "services", Specs: f.specs()})
	stubEngine(t, pubs)
	err := f.update(t, true)
	if err == nil || !strings.Contains(err.Error(), "port conflict") {
		t.Fatalf("update = %v, want a port conflict", err)
	}
	if strings.Contains(err.Error(), "rm -rf") || strings.Contains(err.Error(), "docker stop") {
		t.Errorf("error leaks the unsafe name or builds a command from it: %v", err)
	}
}

func TestParsePublishedBinds_HostAddresses(t *testing.T) {
	got := parsePublishedBinds("0.0.0.0:8207->8102/tcp, [::]:8207->8102/tcp, 127.0.0.1:53->53/udp, :::9000->9000/tcp")
	want := []portBind{
		{PortSpec{8207, "tcp"}, "0.0.0.0"},
		{PortSpec{8207, "tcp"}, "::"},
		{PortSpec{53, "udp"}, "127.0.0.1"},
		{PortSpec{9000, "tcp"}, "::"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("binds = %+v, want %+v", got, want)
	}
}

func TestComposePublishedHosts(t *testing.T) {
	got := ComposePublishedHosts(`services:
  app:
    ports:
      - "8207:8102"
      - "127.0.0.1:8208:8102/udp"
      - "[::1]:8209:8102/udp"
      - target: 8102
        published: 8210
        host_ip: 10.0.0.5
        protocol: udp
      - "${BIND:-127.0.0.1}:8211:80"
      - "${B}:8212:80/udp"
      - "${BIND:-/run}:${PORT:-8213}:80"
      - target: 80
        published: 8214
        host_ip: "${LONG_IP:-10.0.0.9}"
`)
	want := map[PortSpec][]string{
		{8207, "tcp"}: {""},
		{8208, "udp"}: {"127.0.0.1"},
		{8209, "udp"}: {"::1"},
		{8210, "udp"}: {"10.0.0.5"},
		{8211, "tcp"}: {"${BIND:-127.0.0.1}"},
		{8212, "udp"}: {"${B}"},
		{8214, "tcp"}: {"${LONG_IP:-10.0.0.9}"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hosts = %+v, want %+v", got, want)
	}
}

// Ownership in an update-in-place also matches the host address the engine
// reports against the address the incoming compose binds.
func TestUpdateInPlace_OwnershipMatchesHostAddress(t *testing.T) {
	cases := []struct {
		name     string
		composeI string // how the incoming compose binds the udp port
		bound    string // address the engine reports for the own container
		wantErr  bool
	}{
		{"same loopback address", "127.0.0.1", "127.0.0.1", false},
		{"engine wildcard overlaps", "127.0.0.1", "0.0.0.0", false},
		{"compose wildcard overlaps", "", "127.0.0.1", false},
		{"engine reports no address", "127.0.0.1", "", false},
		{"different specific address", "127.0.0.1", "192.168.1.5", true},
		// An address that is interpolated cannot be compared: it is unknown, so
		// the module's own container is still own.
		{"interpolated address with default", "${BIND:-127.0.0.1}", "127.0.0.1", false},
		{"interpolated address without default", "${B}", "192.168.1.5", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			mapping := itoa(f.udp) + ":5060/udp"
			if tc.composeI != "" {
				mapping = tc.composeI + ":" + mapping
			}
			writeFile(t, f.composePath, "services:\n  voip:\n    image: ghcr.io/x/voip:2\n    container_name: citadel-voip\n    ports:\n      - \""+mapping+"\"\n")
			own := containerPublication{Name: "citadel-voip", Project: "services", Specs: f.specs()}
			own.Binds = []portBind{
				{PortSpec{f.tcp, "tcp"}, ""},
				{PortSpec{f.udp, "udp"}, tc.bound},
			}
			stubEngine(t, []containerPublication{own})
			err := f.update(t, true)
			if tc.wantErr != (err != nil) {
				t.Fatalf("update err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "port conflict") {
				t.Errorf("err = %v, want a port conflict", err)
			}
		})
	}
}

// A module whose compose pins a non-default (here mixed-case) container name
// resolves to it, and is recognised as owning that container on update.
func TestModuleContainerNames_PinnedNonDefaultName(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	writeNodeManifest(t, dir, "node:\n  name: test\nservices:\n  - name: voip\n    compose_file: ./services/voip.yml\n")
	writeFile(t, filepath.Join(servicesDir, "voip.yml"),
		"services:\n  voip:\n    image: x\n    container_name: Voip-Main\n")
	stubEngine(t, []containerPublication{
		{Name: "Voip-Main", Project: "services"},
		{Name: "citadel-other", Project: "services"},
	})
	got := ModuleContainerNames("voip", servicesDir)
	if !reflect.DeepEqual(got, []string{"Voip-Main"}) {
		t.Fatalf("ModuleContainerNames = %v, want [Voip-Main]", got)
	}
	if !ownContainerNamed("Voip-Main", "voip", servicesDir) {
		t.Error("the pinned mixed-case container must be recognised as the module's own")
	}
}

func TestModuleContainerNames_DefaultAndGenerated(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	writeNodeManifest(t, dir, "node:\n  name: test\nservices:\n  - name: bridge\n    compose_file: ./services/bridge.yml\n")
	composePath := filepath.Join(servicesDir, "bridge.yml")
	writeFile(t, composePath, "services:\n  api:\n    image: x\n")
	stubEngine(t, []containerPublication{
		{Name: "services-api-1", Project: "services", ConfigFiles: composePath},
	})
	got := ModuleContainerNames("bridge", servicesDir)
	if !reflect.DeepEqual(got, []string{"citadel-bridge", "services-api-1"}) {
		t.Fatalf("ModuleContainerNames = %v, want default and generated names", got)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
