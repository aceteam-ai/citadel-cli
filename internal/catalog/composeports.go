package catalog

import (
	"net"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ComposePublishedSpecs returns the literal host ports a compose file publishes,
// each with its protocol: the short syntax ("8207:8207/udp",
// "127.0.0.1:53:53/udp", "[::1]:53:53/udp") and the long syntax
// (target/published/protocol). An entry with no protocol is TCP, as in compose.
//
// Only a plain numeric host port counts. A ${VAR} expansion, a host port range
// and a container-only entry publish nothing checkable here, so they are skipped:
// the result is a lower bound, and a caller that uses it to refuse an install
// must treat a missing entry as "unknown", never as "free". Any protocol other
// than tcp or udp (sctp) is skipped as well.
func ComposePublishedSpecs(composeText string) []PortSpec {
	binds := composePublishedBinds(composeText)
	seen := map[PortSpec]bool{}
	var specs []PortSpec
	for _, b := range binds {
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

// ComposePublishedHosts returns, for each host port a compose file publishes,
// the host addresses it binds ("" for a mapping that names none, which binds
// every interface). It covers exactly the ports ComposePublishedSpecs does.
func ComposePublishedHosts(composeText string) map[PortSpec][]string {
	out := map[PortSpec][]string{}
	for _, b := range composePublishedBinds(composeText) {
		dup := false
		for _, h := range out[b.PortSpec] {
			if h == b.Host {
				dup = true
			}
		}
		if !dup {
			out[b.PortSpec] = append(out[b.PortSpec], b.Host)
		}
	}
	return out
}

func composePublishedBinds(composeText string) []portBind {
	var doc struct {
		Services map[string]struct {
			Ports []yaml.Node `yaml:"ports"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeText), &doc); err != nil {
		return nil
	}
	var binds []portBind
	add := func(host, ip, proto string) {
		port, err := strconv.Atoi(strings.TrimSpace(host))
		if err != nil || port < 1 || port > 65535 {
			return
		}
		proto = strings.ToLower(strings.TrimSpace(proto))
		if proto == "" {
			proto = "tcp"
		}
		if proto != "tcp" && proto != "udp" {
			return
		}
		binds = append(binds, portBind{PortSpec: PortSpec{Port: port, Proto: proto}, Host: strings.TrimSpace(ip)})
	}
	for _, svc := range doc.Services {
		for i := range svc.Ports {
			node := &svc.Ports[i]
			switch node.Kind {
			case yaml.ScalarNode:
				if host, ip, proto, ok := splitShortPort(node.Value); ok {
					add(host, ip, proto)
				}
			case yaml.MappingNode:
				var long struct {
					Published string `yaml:"published"`
					Protocol  string `yaml:"protocol"`
					HostIP    string `yaml:"host_ip"`
				}
				if err := node.Decode(&long); err == nil {
					add(long.Published, long.HostIP, long.Protocol)
				}
			}
		}
	}
	return binds
}

// splitShortPort splits a compose short-syntax port entry into its host-port
// field, host IP (empty when none is named) and protocol suffix. ok is false
// when the entry names no host port (a bare container port).
func splitShortPort(entry string) (host, ip, proto string, ok bool) {
	entry = strings.TrimSpace(entry)
	if i := strings.LastIndex(entry, "/"); i >= 0 {
		entry, proto = entry[:i], entry[i+1:]
	}
	// The host IP may be a bracketed IPv6 literal that carries colons of its own.
	if strings.HasPrefix(entry, "[") {
		end := strings.Index(entry, "]")
		if end < 0 {
			return "", "", "", false
		}
		ip = entry[1:end]
		entry = strings.TrimPrefix(entry[end+1:], ":")
		entry = "0:" + entry // a stand-in for the IP field
	}
	fields := strings.Split(entry, ":")
	if len(fields) < 2 {
		return "", "", "", false
	}
	if ip == "" && len(fields) >= 3 {
		ip = fields[0]
	}
	return fields[len(fields)-2], ip, proto, true
}

// CheckPortConflictProto is CheckPortConflict for either transport. TCP is
// exactly CheckPortConflict; UDP binds a datagram socket on the port, which is
// what a second published UDP mapping would collide with. Any other protocol is
// treated as TCP, matching the engine's default.
func CheckPortConflictProto(port int, proto string) bool {
	if !strings.EqualFold(strings.TrimSpace(proto), "udp") {
		return CheckPortConflict(port)
	}
	pc, err := net.ListenPacket("udp", ":"+strconv.Itoa(port))
	if err != nil {
		return true // port is in use
	}
	pc.Close()
	return false
}
