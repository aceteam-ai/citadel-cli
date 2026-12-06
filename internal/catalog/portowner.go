package catalog

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Host-port conflict attribution (aceteam-ai/citadel-cli#1782).
//
// A fixed host port that a module publishes can be held by a container that
// citadel does not manage -- typically a hand-run copy of the same stack. The
// install then fails with only "port conflict: port(s) [8207] already in use",
// which does not tell the operator what to stop (or whether stopping it is even
// citadel's business). This file looks the owning container up through the
// resolved container runtime, classifies it as citadel-managed or not, and
// renders the exact command that frees the port.
//
// Ownership is judged conservatively, from two independent pieces of evidence:
//
//  1. the container name matches the `container_name:` of a compose file that a
//     service in the node's installed-services manifest (<configDir>/citadel.yaml,
//     the file cmd's hasService reads) points at; or
//  2. the container carries a compose project config-file label
//     (com.docker.compose.project.config_files) naming the compose file of a
//     service in that same manifest.
//
// A label that merely points into the node's services dir is NOT enough: the
// module currently being installed is not in the manifest yet, so a hand-run
// container using the same file is still unmanaged. Everything else -- including
// a container whose name merely follows the citadel-<name> convention -- is
// reported as unmanaged.

// PortOwner is one container publishing a host port that an install or start
// needs. Managed is true only on the evidence described in the file comment;
// Service is the manifest service name when it could be resolved.
type PortOwner struct {
	Name    string
	Ports   []int
	Managed bool
	Service string
}

// containerPublication is one row of the runtime's running-container `ps`
// listing: the container name, the host ports it publishes, and the compose
// project labels that reveal which compose file created it.
type containerPublication struct {
	Name        string
	Ports       []int
	ConfigFiles string
	WorkingDir  string
}

// containerPublicationFormat is the `--format` template for the owner lookup.
// The label columns resolve to an empty value when the label is absent (docker)
// or to "<no value>" (podman), normalized by templateLabelValue.
const containerPublicationFormat = `{{.Names}}\t{{.Ports}}\t{{.Label "com.docker.compose.project.config_files"}}\t{{.Label "com.docker.compose.project.working_dir"}}`

// portOwnerPublicationsFn is the runtime-query seam. Tests replace it so owner
// reporting is exercised without a live container engine.
var portOwnerPublicationsFn = listContainerPublications

// installedService / installedServicesManifest are the minimal subset of the
// node's citadel.yaml the ownership check needs. It is the same file the cmd
// layer's hasService reads; keeping the struct here avoids a catalog -> cmd
// import.
type installedService struct {
	Name        string `yaml:"name"`
	ComposeFile string `yaml:"compose_file,omitempty"`
}

type installedServicesManifest struct {
	Services []installedService `yaml:"services"`
}

// FindPortOwners reports every container publishing any of ports, with its
// ownership classification. servicesDir is the node's services directory
// (<configDir>/services); the manifest is read from its parent. Best-effort: an
// unavailable runtime yields nil, never an error.
func FindPortOwners(ports []int, servicesDir string) []PortOwner {
	if len(ports) == 0 {
		return nil
	}
	want := make(map[int]bool, len(ports))
	for _, p := range ports {
		want[p] = true
	}

	manifest := readInstalledServices(servicesDir)
	manifestNames := map[string]bool{}
	if manifest != nil {
		for _, svc := range manifest.Services {
			if name := strings.TrimSpace(svc.Name); name != "" {
				manifestNames[name] = true
			}
		}
	}
	byContainerName := managedServiceByContainerName(manifest, servicesDir)

	var owners []PortOwner
	for _, pub := range portOwnerPublicationsFn() {
		var held []int
		for _, p := range pub.Ports {
			if want[p] {
				held = append(held, p)
			}
		}
		if len(held) == 0 {
			continue
		}
		sort.Ints(held)
		owner := PortOwner{Name: pub.Name, Ports: held}
		if svc, ok := byContainerName[pub.Name]; ok {
			owner.Managed, owner.Service = true, svc
		} else if svc, ok := composeLabelOwner(pub, servicesDir, manifestNames); ok {
			owner.Managed, owner.Service = true, svc
		}
		owners = append(owners, owner)
	}
	sort.SliceStable(owners, func(i, j int) bool { return owners[i].Name < owners[j].Name })
	return owners
}

// PortConflictHint looks up the containers publishing ports and renders the
// operator hint. An empty engineBin resolves the runtime. Returns "" when no
// owning container can be identified (no runtime, or the port is held by a host
// process rather than a container).
func PortConflictHint(ports []int, servicesDir, engineBin string) string {
	owners := FindPortOwners(ports, servicesDir)
	if len(owners) == 0 {
		return ""
	}
	if engineBin == "" {
		engineBin = SelectContainerRuntime().EngineBin
	}
	return FormatPortOwners(owners, engineBin)
}

// FormatPortOwners renders the hint text for already-resolved owners. Each owner
// is named, marked managed or unmanaged, and followed by the exact command that
// frees the port: `citadel stop <service>` for a managed service (the CLI knows
// how to stop it), or `<engine> stop/rm <name>` for an unmanaged container.
func FormatPortOwners(owners []PortOwner, engineBin string) string {
	if len(owners) == 0 {
		return ""
	}
	if engineBin == "" {
		engineBin = "docker"
	}
	var b strings.Builder
	for _, o := range owners {
		ports := formatPortList(o.Ports)
		switch {
		case o.Managed && o.Service != "":
			fmt.Fprintf(&b, "  port %s is held by container %q (citadel-managed service %q)\n", ports, o.Name, o.Service)
			fmt.Fprintf(&b, "  to free it, stop the service: citadel stop %s\n", o.Service)
		case o.Managed:
			fmt.Fprintf(&b, "  port %s is held by container %q (citadel-managed; service name could not be resolved)\n", ports, o.Name)
			fmt.Fprintf(&b, "  to free it: %s stop %s && %s rm %s\n", engineBin, o.Name, engineBin, o.Name)
		default:
			fmt.Fprintf(&b, "  port %s is held by container %q (unmanaged: not a citadel service on this node)\n", ports, o.Name)
			fmt.Fprintf(&b, "  to free it: %s stop %s && %s rm %s\n", engineBin, o.Name, engineBin, o.Name)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// hostPortInErrorRe matches a host-port bind target inside a compose/engine
// error, e.g. "0.0.0.0:8207", "[::]:8207", "127.0.0.1:8207-8208". The host
// part is only used to locate the port; attribution goes through the runtime.
var hostPortInErrorRe = regexp.MustCompile(`(?:[0-9]{1,3}(?:\.[0-9]{1,3}){3}|\[[0-9a-fA-F:]+\]|::):([0-9]{1,5})(?:-([0-9]{1,5}))?`)

// HostPortsInComposeError extracts the host ports from a compose/engine error
// that reports a host-port bind failure. It returns nil for any other error, so
// callers can use it as the "is this a port collision?" test too.
func HostPortsInComposeError(text string) []int {
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "address already in use") && !strings.Contains(lower, "already allocated") {
		return nil
	}
	var ports []int
	seen := map[int]bool{}
	for _, m := range hostPortInErrorRe.FindAllStringSubmatch(text, -1) {
		lo, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		hi := lo
		if m[2] != "" {
			if h, err := strconv.Atoi(m[2]); err == nil {
				hi = h
			}
		}
		if hi < lo {
			lo, hi = hi, lo
		}
		for p := lo; p <= hi && p <= 65535; p++ {
			if p > 0 && !seen[p] {
				seen[p] = true
				ports = append(ports, p)
			}
		}
	}
	sort.Ints(ports)
	return ports
}

// listContainerPublications queries the resolved runtime for the RUNNING
// containers with their published ports and compose labels. Only a running
// container can actually hold a host port, so stopped containers are excluded --
// otherwise a stopped managed copy of the same module would be blamed for a
// conflict it does not cause. Best-effort: a missing engine or a failed query
// yields nil.
func listContainerPublications() []containerPublication {
	rt := SelectContainerRuntime()
	if _, err := exec.LookPath(rt.EngineBin); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := rt.EngineCommandContext(ctx, "ps", "--format", containerPublicationFormat).Output()
	if err != nil {
		return nil
	}
	return parseContainerPublications(string(out))
}

// parseContainerPublications parses the tab-separated `ps --format` output.
func parseContainerPublications(out string) []containerPublication {
	var pubs []containerPublication
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		name := strings.TrimSpace(fields[0])
		if name == "" {
			continue
		}
		pub := containerPublication{Name: name}
		if len(fields) > 1 {
			pub.Ports = ParsePublishedPorts(fields[1])
		}
		if len(fields) > 2 {
			pub.ConfigFiles = templateLabelValue(fields[2])
		}
		if len(fields) > 3 {
			pub.WorkingDir = templateLabelValue(fields[3])
		}
		pubs = append(pubs, pub)
	}
	return pubs
}

// templateLabelValue normalizes a `{{.Label "k"}}` column: docker prints an
// empty string for an unset label while podman prints "<no value>".
func templateLabelValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "<no value>" {
		return ""
	}
	return v
}

// ParsePublishedPorts extracts the HOST ports from a `docker ps`/`podman ps`
// .Ports string. Mappings look like "0.0.0.0:8207->8102/tcp", a range
// "0.0.0.0:8207-8208->8102-8103/tcp", or an IPv6 bind "[::]:8207->8102/tcp".
// Every port inside a published range is reported (so a conflict on 8208 is
// still attributed to a container that published 8207-8208). Mappings with no
// host side ("8102/tcp") publish nothing and are skipped.
func ParsePublishedPorts(s string) []int {
	seen := map[int]bool{}
	var ports []int
	addRange := func(lo, hi int) {
		if hi < lo {
			lo, hi = hi, lo
		}
		if lo < 1 {
			lo = 1
		}
		if hi > 65535 {
			hi = 65535
		}
		for p := lo; p <= hi; p++ {
			if !seen[p] {
				seen[p] = true
				ports = append(ports, p)
			}
		}
	}
	for _, mapping := range strings.Split(s, ",") {
		mapping = strings.TrimSpace(mapping)
		arrow := strings.Index(mapping, "->")
		if arrow < 0 {
			continue
		}
		hostSide := strings.TrimSpace(mapping[:arrow])
		colon := strings.LastIndex(hostSide, ":")
		if colon < 0 {
			continue
		}
		spec := strings.TrimSpace(hostSide[colon+1:])
		parts := strings.SplitN(spec, "-", 2)
		lo, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			continue
		}
		hi := lo
		if len(parts) == 2 {
			if h, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
				hi = h
			}
		}
		addRange(lo, hi)
	}
	sort.Ints(ports)
	return ports
}

// readInstalledServices reads <configDir>/citadel.yaml for the services dir
// <configDir>/services. Best-effort: a missing or malformed manifest yields nil,
// and every owner then classifies as unmanaged.
func readInstalledServices(servicesDir string) *installedServicesManifest {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Clean(servicesDir)), "citadel.yaml"))
	if err != nil {
		return nil
	}
	var m installedServicesManifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil
	}
	return &m
}

// managedServiceByContainerName maps each manifest service's compose
// container_name to the service name. A service with no compose file, no
// container_name, or a missing/unreadable compose contributes nothing.
func managedServiceByContainerName(m *installedServicesManifest, servicesDir string) map[string]string {
	out := map[string]string{}
	if m == nil {
		return out
	}
	configDir := filepath.Dir(filepath.Clean(servicesDir))
	for _, svc := range m.Services {
		name := strings.TrimSpace(svc.Name)
		if name == "" {
			continue
		}
		composePath := strings.TrimSpace(svc.ComposeFile)
		if composePath == "" {
			composePath = filepath.Join("services", name+".yml")
		}
		if !filepath.IsAbs(composePath) {
			composePath = filepath.Join(configDir, composePath)
		}
		data, err := os.ReadFile(composePath)
		if err != nil {
			continue
		}
		if cn := ParseComposeContainerName(string(data)); cn != "" {
			if _, exists := out[cn]; !exists {
				out[cn] = name
			}
		}
	}
	return out
}

// composeLabelOwner reports whether pub's compose project labels name the
// compose file of a service in the node's installed-services manifest. This
// catches modules whose container_name is generated, e.g. the WhatsApp bridge's
// <project>-bridge-N. A config-file label that points into the services dir but
// names a module not in the manifest is NOT managed: it is indistinguishable
// from a hand-run copy of the same stack (the module being installed is not in
// the manifest yet).
func composeLabelOwner(pub containerPublication, servicesDir string, manifestNames map[string]bool) (string, bool) {
	for _, raw := range strings.Split(pub.ConfigFiles, ",") {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) && pub.WorkingDir != "" {
			path = filepath.Join(pub.WorkingDir, path)
		}
		if !pathWithinDir(path, servicesDir) {
			continue
		}
		if svc := serviceNameFromComposePath(path); svc != "" && manifestNames[svc] {
			return svc, true
		}
	}
	return "", false
}

// serviceNameFromComposePath derives the service (module) name from a compose
// file path: "<name>.yml", plus the "<name>.sandbox.yml" / ".gpu.yml" /
// ".ram.yml" override variants the install path can add as a second -f.
func serviceNameFromComposePath(path string) string {
	base := filepath.Base(path)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	for _, suffix := range []string{".sandbox", ".gpu", ".ram"} {
		base = strings.TrimSuffix(base, suffix)
	}
	return base
}

// pathWithinDir reports whether path is dir or below it, after making both
// absolute.
func pathWithinDir(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// formatPortList renders a port list for the hint ("8207" or "8207, 8208").
func formatPortList(ports []int) string {
	if len(ports) == 0 {
		return ""
	}
	out := make([]string, len(ports))
	for i, p := range ports {
		out[i] = strconv.Itoa(p)
	}
	return strings.Join(out, ", ")
}
