package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/nodedirhash"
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
// Ownership is judged conservatively. A container is citadel-managed only when
// BOTH of these hold:
//
//  1. its compose project label (com.docker.compose.project) is EXACTLY the
//     project citadel derives for this node: the sanitized services-dir
//     basename, or "citadel-nodedir-"+nodedirhash.NodeDirHash(nodeDir) under a
//     --node-dir/CITADEL_NODE_DIR override; and
//  2. its container name matches citadel's naming for a service in the node's
//     installed-services manifest (<configDir>/citadel.yaml, the file cmd's
//     hasService reads): the service's pinned container_name, the
//     citadel-<service> fallback when no container_name is pinned, or -- when
//     the compose config-file label also names that service's compose file --
//     compose's generated <project>-<service>-N name.
//
// The project-label check stops an image-inherited compose label from making a
// foreign container look managed. A config-file label that merely points into
// the node's services dir is NOT enough on its own: the module currently being
// installed is not in the manifest yet, so a hand-run copy of that stack stays
// unmanaged. Everything else -- including a container whose name merely
// follows the citadel-<name> convention -- is reported as unmanaged.

// PortSpec is a host port together with the transport protocol it is published
// on. Ports reported without a protocol default to TCP.
type PortSpec struct {
	Port  int
	Proto string // "tcp" or "udp"
}

// PortOwner is one container publishing a host port that an install or start
// needs. Managed is true only on the evidence described in the file comment;
// Service is the manifest service name when it could be resolved. Ports keeps
// the bare port numbers; Specs carries the same ports with their protocol.
type PortOwner struct {
	Name    string
	Ports   []int
	Specs   []PortSpec
	Managed bool
	Service string
	// Hosts maps each held spec to the host addresses the engine reported for
	// it. A spec absent from the map (or with no addresses) has no reported
	// address, which counts as unknown rather than as a mismatch.
	Hosts map[PortSpec][]string
}

// containerPublication is one row of the runtime's running-container listing:
// the container name, the host ports it publishes, and the compose project
// labels that reveal which compose file created it. Specs keeps the published
// ports' protocol; Ports is the bare-port view older callers expect.
type containerPublication struct {
	Name        string
	Ports       []int
	Specs       []PortSpec
	Binds       []portBind // Specs with the host address the engine reported
	Project     string
	ConfigFiles string
	WorkingDir  string
}

// portBind is one published host port with the host address it is bound on, as
// the engine reports it. Host is "" when the engine named no address.
type portBind struct {
	PortSpec
	Host string
}

// containerPublicationFormat is the `--format` template for the owner lookup.
// `{{json .}}` emits one JSON object per line, so a label value containing a
// comma (as the compose config_files label does) cannot be confused with a
// column separator the way a tab/space-separated template can.
const containerPublicationFormat = `{{json .}}`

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

// manifestService is one installed service resolved enough to decide whether a
// container belongs to it: its module name, resolved compose path, pinned
// container_name (empty when compose generates the name), and the compose
// service keys used for compose's generated <project>-<service>-N names.
type manifestService struct {
	Name        string
	ComposePath string
	Container   string
	ServiceKeys []string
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
	return findPortOwners(func(spec PortSpec) bool { return want[spec.Port] }, servicesDir)
}

// findPortOwnersFor is FindPortOwners with the protocol kept: only a
// publication on the same port AND protocol matches a requested spec.
func findPortOwnersFor(specs []PortSpec, servicesDir string) []PortOwner {
	if len(specs) == 0 {
		return nil
	}
	want := make(map[PortSpec]bool, len(specs))
	for _, spec := range specs {
		want[normalizePortSpec(spec)] = true
	}
	return findPortOwners(func(spec PortSpec) bool { return want[spec] }, servicesDir)
}

// findPortOwners reports every container publishing a matching port, with its
// ownership classification. Both FindPortOwners and findPortOwnersFor share
// this walk so ownership evidence cannot drift between the two views.
func findPortOwners(match func(PortSpec) bool, servicesDir string) []PortOwner {
	project := citadelProject(servicesDir)
	services := readManifestServices(servicesDir)

	var owners []PortOwner
	for _, pub := range portOwnerPublicationsFn() {
		// No container is skipped for its name: a holder whose name is not in
		// citadel's lowercase service charset (mixed case is legal for an engine)
		// is still a holder, and classifies as unmanaged because no manifest
		// service matches it. Skipping it would hide a foreign publisher from the
		// "every publisher is own" rule.
		seenSpec := map[PortSpec]bool{}
		seenPort := map[int]bool{}
		var held []int
		var heldSpecs []PortSpec
		for _, spec := range pub.portSpecs() {
			if !match(spec) || seenSpec[spec] {
				continue
			}
			seenSpec[spec] = true
			heldSpecs = append(heldSpecs, spec)
			if !seenPort[spec.Port] {
				seenPort[spec.Port] = true
				held = append(held, spec.Port)
			}
		}
		if len(heldSpecs) == 0 {
			continue
		}
		sort.Ints(held)
		sort.Slice(heldSpecs, func(i, j int) bool {
			if heldSpecs[i].Port != heldSpecs[j].Port {
				return heldSpecs[i].Port < heldSpecs[j].Port
			}
			return heldSpecs[i].Proto < heldSpecs[j].Proto
		})
		owner := PortOwner{Name: pub.Name, Ports: held, Specs: heldSpecs, Hosts: pub.hostsFor(heldSpecs)}
		if svc, ok := managedServiceFor(pub, services, project); ok {
			owner.Managed, owner.Service = true, svc
		}
		owners = append(owners, owner)
	}
	sort.SliceStable(owners, func(i, j int) bool { return owners[i].Name < owners[j].Name })
	return owners
}

// portSpecs returns the publication's ports with protocol, falling back to TCP
// for fixtures and callers that recorded only bare ports.
func (p containerPublication) portSpecs() []PortSpec {
	if len(p.Specs) > 0 {
		specs := make([]PortSpec, 0, len(p.Specs))
		for _, spec := range p.Specs {
			specs = append(specs, normalizePortSpec(spec))
		}
		return specs
	}
	specs := make([]PortSpec, 0, len(p.Ports))
	for _, port := range p.Ports {
		specs = append(specs, PortSpec{Port: port, Proto: "tcp"})
	}
	return specs
}

// hostsFor returns the host addresses the engine reported for each of specs.
func (p containerPublication) hostsFor(specs []PortSpec) map[PortSpec][]string {
	if len(p.Binds) == 0 {
		return nil
	}
	want := make(map[PortSpec]bool, len(specs))
	for _, s := range specs {
		want[s] = true
	}
	out := map[PortSpec][]string{}
	for _, b := range p.Binds {
		spec := normalizePortSpec(b.PortSpec)
		if !want[spec] || b.Host == "" {
			continue
		}
		out[spec] = append(out[spec], b.Host)
	}
	return out
}

// normalizePortSpec lowercases the protocol and defaults anything that is not
// udp (including the empty string) to tcp.
func normalizePortSpec(spec PortSpec) PortSpec {
	proto := strings.ToLower(strings.TrimSpace(spec.Proto))
	if proto != "udp" {
		proto = "tcp"
	}
	return PortSpec{Port: spec.Port, Proto: proto}
}

// managedServiceFor classifies a publication. The compose project label must be
// exactly citadel's project for this node; the name must then match a manifest
// service (directly, or -- for compose-generated names -- with the config-file
// label as extra evidence). Anything else is unmanaged.
func managedServiceFor(pub containerPublication, services []manifestService, project string) (string, bool) {
	if project == "" || pub.Project != project {
		return "", false
	}
	for _, svc := range services {
		if matchesContainer(pub.Name, svc, project) {
			return svc.Name, true
		}
	}
	for _, svc := range services {
		if composeFileMatches(pub, svc) && matchesGeneratedContainer(pub.Name, svc, project) {
			return svc.Name, true
		}
	}
	return "", false
}

// matchesContainer reports whether name is the name citadel would give svc:
// its pinned container_name, or the citadel-<service> fallback when no
// container_name is pinned.
func matchesContainer(name string, svc manifestService, project string) bool {
	if !validContainerName(name) {
		return false
	}
	if svc.Container != "" {
		return name == svc.Container
	}
	return name == "citadel-"+svc.Name
}

// matchesGeneratedContainer reports whether name is compose's generated
// <project>-<service>-N (or underscore variant) name for svc, for services
// that do not pin a container_name. Callers must also require the config-file
// label to point at svc's compose file: the generated name alone is not
// distinctive enough.
func matchesGeneratedContainer(name string, svc manifestService, project string) bool {
	if svc.Container != "" {
		return false
	}
	for _, key := range svc.ServiceKeys {
		if nameMatchesGenerated(name, project, key) {
			return true
		}
	}
	return false
}

// nameMatchesGenerated reports whether name is <project><sep><service><sep><N>
// for sep in "-" or "_", with N a non-empty run of digits.
func nameMatchesGenerated(name, project, service string) bool {
	if project == "" || service == "" {
		return false
	}
	for _, sep := range []string{"-", "_"} {
		prefix := project + sep + service + sep
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		tail := strings.TrimPrefix(name, prefix)
		if tail == "" {
			continue
		}
		allDigits := true
		for _, r := range tail {
			if r < '0' || r > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return true
		}
	}
	return false
}

// composeFileMatches reports whether pub's compose config-file label names svc's
// resolved compose file.
func composeFileMatches(pub containerPublication, svc manifestService) bool {
	if pub.ConfigFiles == "" || svc.ComposePath == "" {
		return false
	}
	for _, raw := range strings.Split(pub.ConfigFiles, ",") {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) && pub.WorkingDir != "" {
			path = filepath.Join(pub.WorkingDir, path)
		}
		if samePath(path, svc.ComposePath) {
			return true
		}
	}
	return false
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

// PortConflictHintFor is PortConflictHint with the protocol respected: only a
// container publishing the conflicting port on the SAME protocol is named, so
// a UDP holder is not blamed for a TCP bind failure (or the reverse).
func PortConflictHintFor(specs []PortSpec, servicesDir, engineBin string) string {
	owners := findPortOwnersFor(specs, servicesDir)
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
// how to stop it), or `<engine> stop/rm '<name>'` for an unmanaged container.
// Container names are only rendered inside a shell command when they are in the
// engine name charset, and are single-quoted so a hostile name can never inject
// shell syntax.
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
		if o.Managed && o.Service != "" && validEngineName(o.Service) {
			fmt.Fprintf(&b, "  port %s is held by container %q (citadel-managed service %q)\n", ports, o.Name, o.Service)
			fmt.Fprintf(&b, "  to free it, stop the service: citadel stop %s\n", o.Service)
			continue
		}
		fmt.Fprintf(&b, "  port %s is held by container %q (unmanaged: not a citadel service on this node)\n", ports, o.Name)
		if validContainerName(o.Name) {
			quoted := shellQuote(o.Name)
			fmt.Fprintf(&b, "  to free it: %s stop %s && %s rm %s\n", engineBin, quoted, engineBin, quoted)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// shellQuote single-quotes an engine-safe name for display inside a shell
// command. validContainerName restricts the name to [a-zA-Z0-9][a-zA-Z0-9_.-]*, so a
// single-quoted value cannot contain a quote or any other shell metacharacter.
func shellQuote(s string) string {
	return "'" + s + "'"
}

// bindHostPortRe matches a host-port bind target ONLY when it directly follows
// one of Docker's bind-failure phrases. Anchoring on the phrase is what keeps
// unrelated IP:port text (an image registry, a URL) and the container-side
// port of "failed to bind host port for HOST:PORT:CONTAINER:PORT/tcp" out of
// the result. The host may be a bracketed IPv6 literal, the bare "::" address,
// or a colon-free IPv4/hostname; the port must be followed by ":", "/",
// whitespace or the end of the text (an optional -HIGH range is allowed).
var bindHostPortRe = regexp.MustCompile(`(?i)(?:` +
	`failed to bind host port for |` +
	`failed to bind host port |` +
	`Bind for |` +
	`listen tcp4 |listen tcp6 |listen tcp |` +
	`listen udp4 |listen udp6 |listen udp |` +
	`exposing port TCP |exposing port UDP ` +
	`)(?:\[[0-9A-Fa-f:.%a-zA-Z]*\]|::|[0-9A-Za-z_.%-]+|):([0-9]{1,5})(?:-([0-9]{1,5}))?(?:[:/\s]|$)`)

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
	for _, m := range bindHostPortRe.FindAllStringSubmatch(text, -1) {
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

// bindHostPortSpecRe is the protocol-aware sibling of bindHostPortRe. It keeps
// the same anchored host/port shape but captures the bind phrase, so a UDP
// failure can be told from a TCP one.
var bindHostPortSpecRe = regexp.MustCompile(`(?i)(` +
	`failed to bind host port for |` +
	`failed to bind host port |` +
	`Bind for |` +
	`listen tcp4 |listen tcp6 |listen tcp |` +
	`listen udp4 |listen udp6 |listen udp |` +
	`exposing port TCP |exposing port UDP ` +
	`)(?:\[[0-9A-Fa-f:.%a-zA-Z]*\]|::|[0-9A-Za-z_.%-]+|):([0-9]{1,5})(?:-([0-9]{1,5}))?(?:[:/\s]|$)`)

// HostPortSpecsInComposeError is HostPortsInComposeError with the transport
// protocol kept, so a holder publishing the port on the other protocol is not
// blamed for the conflict. A bind failure that names no protocol is reported as
// TCP; HostPortSpecsInComposeErrorFor resolves it from what the starting module
// publishes.
func HostPortSpecsInComposeError(text string) []PortSpec {
	return HostPortSpecsInComposeErrorFor(text, nil)
}

// HostPortSpecsInComposeErrorFor is HostPortSpecsInComposeError for a caller
// that knows what the failing compose publishes (ComposePublishedSpecs).
//
// Docker's "Bind for <ip>:<port> failed: port is already allocated" is raised by
// the per-protocol port allocator but its text carries no protocol, so a UDP
// collision reads exactly like a TCP one (see the sources cited in
// portowner_test.go). For such a failure the protocol comes from published: a
// port the module publishes only on UDP is a UDP conflict, one it publishes on
// both is reported on both, and with no evidence the failure stays TCP, as it
// always has. A failure whose text names its protocol is never overridden.
func HostPortSpecsInComposeErrorFor(text string, published []PortSpec) []PortSpec {
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "address already in use") && !strings.Contains(lower, "already allocated") {
		return nil
	}
	pubProtos := map[int][]string{}
	for _, p := range published {
		n := normalizePortSpec(p)
		pubProtos[n.Port] = append(pubProtos[n.Port], n.Proto)
	}
	seen := map[PortSpec]bool{}
	var specs []PortSpec
	add := func(port int, proto string) {
		spec := PortSpec{Port: port, Proto: proto}
		if port > 0 && !seen[spec] {
			seen[spec] = true
			specs = append(specs, spec)
		}
	}
	for _, m := range bindHostPortSpecRe.FindAllStringSubmatchIndex(text, -1) {
		lo, err := strconv.Atoi(text[m[4]:m[5]])
		if err != nil {
			continue
		}
		hi := lo
		if m[6] >= 0 {
			if h, err := strconv.Atoi(text[m[6]:m[7]]); err == nil {
				hi = h
			}
		}
		if hi < lo {
			lo, hi = hi, lo
		}
		proto := bindSpecProto(text[m[2]:m[3]], text[m[3]:])
		for p := lo; p <= hi && p <= 65535; p++ {
			if proto != "" {
				add(p, proto)
				continue
			}
			if protos := pubProtos[p]; len(protos) > 0 {
				for _, pp := range protos {
					add(p, pp)
				}
				continue
			}
			add(p, "tcp")
		}
	}
	sort.Slice(specs, func(i, j int) bool {
		if specs[i].Port != specs[j].Port {
			return specs[i].Port < specs[j].Port
		}
		return specs[i].Proto < specs[j].Proto
	})
	return specs
}

// bindSpecProto decides a bind failure's transport from its phrase and the bind
// spec that starts at the matched host. A protocol is explicit in the phrase
// ("listen udp", "listen tcp4", "exposing port UDP") or in a /udp or /tcp suffix
// of the spec, including the container-side "HOST:PORT:CONTAINER:PORT/udp"
// form. It returns "" when the text names none, as Docker's "Bind for" does.
func bindSpecProto(phrase, specRest string) string {
	lp := strings.ToLower(phrase)
	if strings.Contains(lp, "udp") {
		return "udp"
	}
	if strings.Contains(lp, "tcp") {
		return "tcp"
	}
	spec := specRest
	if i := strings.IndexAny(spec, " \t\r\n"); i >= 0 {
		spec = spec[:i]
	}
	spec = strings.ToLower(strings.TrimRight(spec, ":/"))
	switch {
	case strings.HasSuffix(spec, "/udp"):
		return "udp"
	case strings.HasSuffix(spec, "/tcp"):
		return "tcp"
	}
	return ""
}

// listContainerPublications queries the resolved runtime for the RUNNING
// containers with their published ports and compose labels. Only a running
// container can actually hold a host port, so stopped containers are excluded --
// otherwise a stopped managed copy of the same module would be blamed for a
// conflict it does not cause. Best-effort: a missing engine or a failed query
// yields nil.
func listContainerPublications() []containerPublication {
	return listContainers(false)
}

// listContainers is listContainerPublications, optionally including stopped
// containers (`ps -a`): the name and labels of a stopped container are still the
// engine's evidence of who created it, although it publishes no ports.
func listContainers(all bool) []containerPublication {
	rt := SelectContainerRuntime()
	if _, err := exec.LookPath(rt.EngineBin); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	args := []string{"ps", "--format", containerPublicationFormat}
	if all {
		args = []string{"ps", "-a", "--format", containerPublicationFormat}
	}
	out, err := rt.EngineCommandContext(ctx, args...).Output()
	if err != nil {
		return nil
	}
	return parseContainerPublications(string(out))
}

// psJSONRow is the subset of `ps --format '{{json .}}'` this file needs. Labels
// is kept raw because Docker renders it as a comma-separated "k=v,k=v" string
// while podman may render it as a JSON object.
type psJSONRow struct {
	Names  string          `json:"Names"`
	Ports  string          `json:"Ports"`
	Labels json.RawMessage `json:"Labels"`
}

// parseContainerPublications parses the newline-delimited JSON output of
// `ps --format '{{json .}}'`.
func parseContainerPublications(out string) []containerPublication {
	var pubs []containerPublication
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row psJSONRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			continue
		}
		name := strings.TrimSpace(row.Names)
		if i := strings.IndexByte(name, ','); i >= 0 {
			name = strings.TrimSpace(name[:i])
		}
		// A name outside the engine charset is never dropped (that would hide a
		// holder), but it is also never carried: it could be interpolated into a
		// hinted shell command and belongs in no error/job result. The holder keeps
		// a fixed placeholder, matches no manifest service and gets no command.
		if !validContainerName(name) {
			name = unrepresentableContainerName
		}
		labels := parseContainerLabels(row.Labels)
		pubs = append(pubs, containerPublication{
			Name:        name,
			Ports:       ParsePublishedPorts(row.Ports),
			Specs:       ParsePublishedPortSpecs(row.Ports),
			Binds:       parsePublishedBinds(row.Ports),
			Project:     sanitizeLabelValue(labels["com.docker.compose.project"]),
			ConfigFiles: sanitizeLabelValue(labels["com.docker.compose.project.config_files"]),
			WorkingDir:  sanitizeLabelValue(labels["com.docker.compose.project.working_dir"]),
		})
	}
	return pubs
}

// parseContainerLabels decodes a `ps` Labels field in either form: a
// comma-separated "k=v,k=v" string (Docker) or a JSON object (podman).
func parseContainerLabels(raw json.RawMessage) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return splitLabelString(s)
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err == nil {
		return m
	}
	return nil
}

// labelEntryRe locates "key=" boundaries in a comma-separated label string.
var labelEntryRe = regexp.MustCompile(`(?:^|,)([A-Za-z0-9._-]+)=`)

// splitLabelString splits Docker's comma-separated label string. It finds each
// key= boundary so a value that itself contains commas (the compose
// config_files label lists multiple files) is kept intact up to the next key.
func splitLabelString(s string) map[string]string {
	out := map[string]string{}
	matches := labelEntryRe.FindAllStringSubmatchIndex(s, -1)
	for i, m := range matches {
		key := s[m[2]:m[3]]
		valStart := m[1]
		valEnd := len(s)
		if i+1 < len(matches) {
			valEnd = matches[i+1][0]
		}
		if valStart > valEnd {
			continue
		}
		out[key] = strings.TrimSpace(s[valStart:valEnd])
	}
	return out
}

// sanitizeLabelValue drops a label value that is unusable or unsafe to keep:
// docker's empty value and podman's "<no value>" placeholder become "", and a
// value containing a control character (newline, tab, escape) is discarded
// rather than allowed to leak into a path match or the terminal.
func sanitizeLabelValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "<no value>" {
		return ""
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return ""
		}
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

// ParsePublishedPortSpecs is ParsePublishedPorts with the protocol kept. The
// mapping's protocol is the suffix after the container port ("...->8102/udp");
// a mapping with no protocol suffix is TCP.
func ParsePublishedPortSpecs(s string) []PortSpec {
	seen := map[PortSpec]bool{}
	var specs []PortSpec
	for _, b := range parsePublishedBinds(s) {
		if !seen[b.PortSpec] {
			seen[b.PortSpec] = true
			specs = append(specs, b.PortSpec)
		}
	}
	sort.Slice(specs, func(i, j int) bool {
		if specs[i].Port != specs[j].Port {
			return specs[i].Port < specs[j].Port
		}
		return specs[i].Proto < specs[j].Proto
	})
	return specs
}

// parsePublishedBinds is ParsePublishedPortSpecs with the host address each
// mapping is bound on ("0.0.0.0", "::", "127.0.0.1"), as the engine reports it.
// Host is "" when the mapping names none. One bind is returned per (port,
// protocol, host).
func parsePublishedBinds(s string) []portBind {
	seen := map[portBind]bool{}
	var binds []portBind
	for _, mapping := range strings.Split(s, ",") {
		mapping = strings.TrimSpace(mapping)
		arrow := strings.Index(mapping, "->")
		if arrow < 0 {
			continue
		}
		hostSide := strings.TrimSpace(mapping[:arrow])
		containerSide := strings.TrimSpace(mapping[arrow+2:])
		proto := "tcp"
		if strings.HasSuffix(strings.ToLower(containerSide), "/udp") {
			proto = "udp"
		}
		colon := strings.LastIndex(hostSide, ":")
		if colon < 0 {
			continue
		}
		host := strings.Trim(strings.TrimSpace(hostSide[:colon]), "[]")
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
			b := portBind{PortSpec: PortSpec{Port: p, Proto: proto}, Host: host}
			if !seen[b] {
				seen[b] = true
				binds = append(binds, b)
			}
		}
	}
	return binds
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

// readManifestServices resolves each installed service's compose path, pinned
// container_name and compose service keys. A service with an invalid name or no
// usable compose contributes only what can be resolved safely.
func readManifestServices(servicesDir string) []manifestService {
	m := readInstalledServices(servicesDir)
	if m == nil {
		return nil
	}
	configDir := filepath.Dir(filepath.Clean(servicesDir))
	var out []manifestService
	for _, svc := range m.Services {
		name := strings.TrimSpace(svc.Name)
		if !validEngineName(name) {
			continue
		}
		composePath := strings.TrimSpace(svc.ComposeFile)
		if composePath == "" {
			composePath = filepath.Join("services", name+".yml")
		}
		if !filepath.IsAbs(composePath) {
			composePath = filepath.Join(configDir, composePath)
		}
		ms := manifestService{Name: name, ComposePath: filepath.Clean(composePath)}
		if data, err := os.ReadFile(ms.ComposePath); err == nil {
			text := string(data)
			if cn := ParseComposeContainerName(text); cn != "" && validContainerName(cn) {
				ms.Container = cn
			}
			ms.ServiceKeys = ParseComposeServiceKeys(text)
		}
		out = append(out, ms)
	}
	return out
}

// ParseComposeServiceKeys returns the compose `services:` keys of a compose
// file, sorted. They are the <service> part of compose's generated
// <project>-<service>-N container name.
func ParseComposeServiceKeys(composeText string) []string {
	var doc struct {
		Services map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeText), &doc); err != nil {
		return nil
	}
	keys := make([]string, 0, len(doc.Services))
	for k := range doc.Services {
		if validEngineName(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// composeProjectName mirrors docker compose's default project name for
// servicesDir: its sanitized basename (lowercase, only [a-z0-9_-], other runes
// collapsed to '-'), falling back to "services". This is the project a no-`-p`
// citadel compose invocation uses.
func composeProjectName(servicesDir string) string {
	base := filepath.Base(filepath.Clean(servicesDir))
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	name := strings.Trim(b.String(), "-_")
	if name == "" {
		return "services"
	}
	return name
}

// citadelProject returns the exact compose project label citadel would use for
// this node's services dir: "citadel-nodedir-"+nodedirhash.NodeDirHash(nodeDir) when
// an active CITADEL_NODE_DIR override points at this node dir, otherwise the
// compose default (sanitized services-dir basename). Only an exact match counts
// as managed evidence.
func citadelProject(servicesDir string) string {
	nodeDir := filepath.Dir(filepath.Clean(servicesDir))
	if override := strings.TrimSpace(os.Getenv("CITADEL_NODE_DIR")); override != "" && samePath(override, nodeDir) {
		return "citadel-nodedir-" + nodedirhash.NodeDirHash(nodeDir)
	}
	return composeProjectName(servicesDir)
}

// samePath reports whether a and b resolve to the same absolute cleaned path.
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	absA, err := filepath.Abs(a)
	if err != nil {
		return false
	}
	absB, err := filepath.Abs(b)
	if err != nil {
		return false
	}
	return filepath.Clean(absA) == filepath.Clean(absB)
}

// engineNameRe is the charset citadel accepts for a container or service name
// that may appear in a shell-command hint.
var engineNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)

// validEngineName reports whether s is safe to name in a shell command hint.
// It is the charset citadel uses for service and module names.
func validEngineName(s string) bool {
	return engineNameRe.MatchString(s)
}

// containerNameRe is the charset a container engine accepts for a container
// name: like engineNameRe but case-insensitive, since Docker and Podman allow
// uppercase letters in a name.
var containerNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// validContainerName reports whether s is a container name an engine can hold
// and that is safe to single-quote in a shell command hint.
func validContainerName(s string) bool {
	return containerNameRe.MatchString(s)
}

// unrepresentableContainerName stands in for a container name that is outside
// the engine charset. It fails validContainerName, so it is never quoted into a
// command and matches no service.
const unrepresentableContainerName = "<unrepresentable-name>"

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
