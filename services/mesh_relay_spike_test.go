package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const meshRelaySpikeDocPath = "../docs/design-mesh-service-relay.md"

func readMeshRelaySpikeDoc(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(meshRelaySpikeDocPath)
	if err != nil {
		t.Fatalf("read %s: %v", meshRelaySpikeDocPath, err)
	}
	return string(raw)
}

type meshRelaySpikeConfig struct {
	Enabled bool                 `yaml:"enabled"`
	Pairs   []meshRelaySpikePair `yaml:"pairs"`
}

type meshRelaySpikePair struct {
	MeshPort int    `yaml:"mesh_port"`
	Target   string `yaml:"target"`
}

// validateMeshRelaySpikePairs implements the fail-closed target and port
// validation contract specified in docs/design-mesh-service-relay.md §3.2/§3.3:
//   - target must be canonical literal loopback (127.0.0.1 or ::1) with port in 1..65535;
//   - target port must not appear in ReservedCitadelPorts and must not equal any
//     configured mesh_port of the relay itself;
//   - mesh_port must be in 1..65535, unique across pairs, not in
//     ReservedCitadelPorts / ClaimedHostPorts(), and not reported unavailable by
//     LaneUnavailableHostPort.
func validateMeshRelaySpikePairs(pairs []meshRelaySpikePair) error {
	seenMeshPorts := make(map[int]bool, len(pairs))
	for i, p := range pairs {
		if p.MeshPort < 1 || p.MeshPort > 65535 {
			return fmt.Errorf("pair[%d]: mesh_port %d out of range 1..65535", i, p.MeshPort)
		}
		if seenMeshPorts[p.MeshPort] {
			return fmt.Errorf("pair[%d]: duplicate mesh_port %d", i, p.MeshPort)
		}
		if owner, reserved := ReservedCitadelPorts[p.MeshPort]; reserved {
			return fmt.Errorf("pair[%d]: mesh_port %d is reserved for %s", i, p.MeshPort, owner)
		}
		if owner, unavailable := LaneUnavailableHostPort(p.MeshPort); unavailable {
			return fmt.Errorf("pair[%d]: mesh_port %d collides with %s", i, p.MeshPort, owner)
		}
		seenMeshPorts[p.MeshPort] = true
	}

	for i, p := range pairs {
		host, portStr, err := net.SplitHostPort(p.Target)
		if err != nil {
			return fmt.Errorf("pair[%d]: invalid target %q: %w", i, p.Target, err)
		}
		targetPort, err := strconv.Atoi(portStr)
		if err != nil || targetPort < 1 || targetPort > 65535 {
			return fmt.Errorf("pair[%d]: target port %q out of range 1..65535", i, portStr)
		}
		addr, err := netip.ParseAddr(host)
		if err != nil || addr.Zone() != "" || addr.Is4In6() || addr.String() != host || !addr.IsLoopback() {
			return fmt.Errorf("pair[%d]: target host %q must be a canonical loopback literal", i, host)
		}
		if owner, reserved := ReservedCitadelPorts[targetPort]; reserved {
			return fmt.Errorf("pair[%d]: target port %d is reserved for %s", i, targetPort, owner)
		}
		if seenMeshPorts[targetPort] {
			return fmt.Errorf("pair[%d]: target port %d equals a configured relay mesh_port", i, targetPort)
		}
	}
	return nil
}

func docSection(t *testing.T, doc, heading, nextHeading string) string {
	t.Helper()
	start := strings.Index(doc, heading)
	if start < 0 {
		t.Fatalf("missing heading %q in %s", heading, meshRelaySpikeDocPath)
	}
	rest := doc[start:]
	if nextHeading == "" {
		return rest
	}
	end := strings.Index(rest, nextHeading)
	if end < 0 {
		t.Fatalf("missing following heading %q after %q in %s", nextHeading, heading, meshRelaySpikeDocPath)
	}
	return rest[:end]
}

// TestMeshRelaySpikeDesignDocHygiene pins public-repository hygiene on the #502
// spike design document: neutral phrasing (no personal attribution notes), no
// home-directory paths, and no embedded email addresses.
func TestMeshRelaySpikeDesignDocHygiene(t *testing.T) {
	doc := readMeshRelaySpikeDoc(t)

	homePathPattern := regexp.MustCompile(`/(?:home|Users)/[A-Za-z0-9._-]+`)
	if loc := homePathPattern.FindString(doc); loc != "" {
		t.Errorf("%s contains home-directory path %q", meshRelaySpikeDocPath, loc)
	}
	if strings.Contains(doc, "@") {
		t.Errorf("%s contains disallowed email/user literal '@'", meshRelaySpikeDocPath)
	}

	personalAttribution := regexp.MustCompile(`(?i)(scheduled by [a-z]+|\([a-z]+'s note\))`)
	if loc := personalAttribution.FindString(doc); loc != "" {
		t.Errorf("%s contains personal attribution %q; use neutral role phrasing", meshRelaySpikeDocPath, loc)
	}

	for _, heading := range []string{
		"## 0. Scope",
		"## 1. Problem statement",
		"## 2. What already exists",
		"### 3.1 New package: `internal/meshrelay`",
		"### 3.2 Config",
		"### 3.3 CLI and lifecycle",
		"## 4. Auth decision",
		"## 5. Throughput/latency vs system-mode direct binding",
		"## 6. Container angle",
		"## 8. Verdict",
	} {
		if !strings.Contains(doc, heading) {
			t.Errorf("%s is missing required section heading %q", meshRelaySpikeDocPath, heading)
		}
	}
}

// TestMeshRelaySpikeExampleConfigAndTargetValidation pins the documented
// mesh-relay.yaml example in §3.2 against services/ports.go and verifies that
// the §3.2/§3.3 target-validation contract rejects non-loopback targets,
// out-of-range ports, ReservedCitadelPorts on either side, and the relay's own
// mesh_port.
func TestMeshRelaySpikeExampleConfigAndTargetValidation(t *testing.T) {
	doc := readMeshRelaySpikeDoc(t)
	sec32 := docSection(t, doc, "### 3.2 Config", "### 3.3 CLI and lifecycle")
	sec33 := docSection(t, doc, "### 3.3 CLI and lifecycle", "### 3.4 Explicitly NOT in v1")

	re := regexp.MustCompile("(?s)```yaml\n(.*?)```")
	m := re.FindStringSubmatch(sec32)
	if m == nil {
		t.Fatalf("§3.2 in %s has no fenced yaml config example", meshRelaySpikeDocPath)
	}

	var cfg meshRelaySpikeConfig
	dec := yaml.NewDecoder(strings.NewReader(m[1]))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		t.Fatalf("decode §3.2 yaml example: %v", err)
	}
	if cfg.Enabled {
		t.Errorf("§3.2 example enabled = true, want false (fail-closed default)")
	}
	if len(cfg.Pairs) == 0 {
		t.Fatalf("§3.2 example has no pairs")
	}
	if err := validateMeshRelaySpikePairs(cfg.Pairs); err != nil {
		t.Fatalf("§3.2 example pair failed validation against services/ports.go: %v", err)
	}

	_, portStr, err := net.SplitHostPort(cfg.Pairs[0].Target)
	if err != nil {
		t.Fatalf("split §3.2 example target: %v", err)
	}
	gotTargetPort, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse §3.2 example target port: %v", err)
	}
	if gotTargetPort != StorageHostPort {
		t.Errorf("§3.2 VersityGW S3 example target port = %d, want services.StorageHostPort (%d)", gotTargetPort, StorageHostPort)
	}

	// Verify §3.2 and §3.3 both explicitly require every validation rule and the
	// operator-facing loopback-trust warning.
	for _, needle := range []string{
		"1..65535",
		"ReservedCitadelPorts",
		"own `mesh_port`",
		"Loopback-trust warning",
	} {
		if !strings.Contains(sec32, needle) {
			t.Errorf("§3.2 is missing required validation/warning specification %q", needle)
		}
	}
	for _, needle := range []string{
		"loopback-only target",
		"1..65535",
		"ReservedCitadelPorts",
		"mesh_port",
		"loopback-trust warning",
	} {
		if !strings.Contains(sec33, needle) {
			t.Errorf("§3.3 is missing required CLI validation/warning specification %q", needle)
		}
	}

	// Valid IPv4 and IPv6 loopback targets must pass.
	valid := []meshRelaySpikePair{
		{MeshPort: 7870, Target: fmt.Sprintf("127.0.0.1:%d", StorageHostPort)},
		{MeshPort: 7871, Target: "[::1]:9400"},
	}
	if err := validateMeshRelaySpikePairs(valid); err != nil {
		t.Fatalf("valid loopback pairs unexpectedly rejected: %v", err)
	}

	// Every ReservedCitadelPorts entry must be unconditionally rejected on BOTH
	// mesh_port and target.
	for reservedPort, owner := range ReservedCitadelPorts {
		if err := validateMeshRelaySpikePairs([]meshRelaySpikePair{
			{MeshPort: reservedPort, Target: fmt.Sprintf("127.0.0.1:%d", StorageHostPort)},
		}); err == nil {
			t.Errorf("mesh_port %d (%s) in ReservedCitadelPorts must be rejected", reservedPort, owner)
		}
		if err := validateMeshRelaySpikePairs([]meshRelaySpikePair{
			{MeshPort: 7870, Target: fmt.Sprintf("127.0.0.1:%d", reservedPort)},
		}); err == nil {
			t.Errorf("target port %d (%s) in ReservedCitadelPorts must be rejected", reservedPort, owner)
		}
	}

	badCases := []struct {
		name  string
		pairs []meshRelaySpikePair
	}{
		{"wildcard IPv4 target", []meshRelaySpikePair{{MeshPort: 7870, Target: "0.0.0.0:8206"}}},
		{"wildcard IPv6 target", []meshRelaySpikePair{{MeshPort: 7870, Target: "[::]:8206"}}},
		{"docker bridge gateway target", []meshRelaySpikePair{{MeshPort: 7870, Target: "172.17.0.1:8206"}}},
		{"private LAN target", []meshRelaySpikePair{{MeshPort: 7870, Target: "192.168.1.10:8206"}}},
		{"mesh CGNAT target", []meshRelaySpikePair{{MeshPort: 7870, Target: "100.64.0.2:8206"}}},
		{"public IP target", []meshRelaySpikePair{{MeshPort: 7870, Target: "198.51.100.4:8206"}}},
		{"IPv4-in-IPv6 mapped target", []meshRelaySpikePair{{MeshPort: 7870, Target: "[::ffff:127.0.0.1]:8206"}}},
		{"unverified hostname target", []meshRelaySpikePair{{MeshPort: 7870, Target: "service.internal:8206"}}},
		{"missing target port", []meshRelaySpikePair{{MeshPort: 7870, Target: "127.0.0.1"}}},
		{"zero target port", []meshRelaySpikePair{{MeshPort: 7870, Target: "127.0.0.1:0"}}},
		{"high target port", []meshRelaySpikePair{{MeshPort: 7870, Target: "127.0.0.1:65536"}}},
		{"zero mesh_port", []meshRelaySpikePair{{MeshPort: 0, Target: "127.0.0.1:8206"}}},
		{"negative mesh_port", []meshRelaySpikePair{{MeshPort: -1, Target: "127.0.0.1:8206"}}},
		{"high mesh_port", []meshRelaySpikePair{{MeshPort: 70000, Target: "127.0.0.1:8206"}}},
		{"target equals own mesh_port", []meshRelaySpikePair{{MeshPort: 7870, Target: "127.0.0.1:7870"}}},
		{"target equals sibling pair mesh_port", []meshRelaySpikePair{
			{MeshPort: 7870, Target: "127.0.0.1:7871"},
			{MeshPort: 7871, Target: "127.0.0.1:8206"},
		}},
		{"duplicate mesh_port", []meshRelaySpikePair{
			{MeshPort: 7870, Target: "127.0.0.1:8206"},
			{MeshPort: 7870, Target: "127.0.0.1:9400"},
		}},
		{"mesh_port in apps range", []meshRelaySpikePair{{MeshPort: AppsPortRangeStart, Target: "127.0.0.1:8206"}}},
		{"mesh_port in fixed compose ports", []meshRelaySpikePair{{MeshPort: TEIEmbeddingPort, Target: "127.0.0.1:8206"}}},
		{"mesh_port in managed module block", []meshRelaySpikePair{{MeshPort: LlamacppHostPort, Target: "127.0.0.1:8206"}}},
		{"mesh_port in app pod range", []meshRelaySpikePair{{MeshPort: AppPodPortRangeStart, Target: "127.0.0.1:8206"}}},
		{"mesh_port in instance range", []meshRelaySpikePair{{MeshPort: InstancePortRangeStart, Target: "127.0.0.1:8206"}}},
	}
	for _, tc := range badCases {
		if err := validateMeshRelaySpikePairs(tc.pairs); err == nil {
			t.Errorf("%s: expected validation failure for %+v, got nil", tc.name, tc.pairs)
		}
	}
}

// TestMeshRelaySpikeContainerSectionConsistency pins §6 Option B and the S3
// note so Option B never relies on reaching a host 127.0.0.1 listener via the
// Docker bridge gateway and never suggests rebinding a host loopback service to
// a bridge or LAN address (staying consistent with Option A's rejection and
// §3.2's loopback-only target rule).
func TestMeshRelaySpikeContainerSectionConsistency(t *testing.T) {
	doc := readMeshRelaySpikeDoc(t)
	sec6 := docSection(t, doc, "## 6. Container angle", "## 7. Risks and open questions")

	for _, required := range []string{
		"**cannot** target a service bound\n  to the *host's* `127.0.0.1` through the Docker bridge gateway",
		"Rebinding that\n  host service to a bridge or LAN IP is forbidden",
		`network_mode: "service:<workload>"`,
		fmt.Sprintf("127.0.0.1:%d", StorageHostPort),
		"MUST NOT be rebound to a Docker bridge or LAN address",
	} {
		normalizedSec := strings.Join(strings.Fields(sec6), " ")
		normalizedReq := strings.Join(strings.Fields(required), " ")
		if !strings.Contains(normalizedSec, normalizedReq) {
			t.Errorf("§6 is missing required container-reachability invariant %q", normalizedReq)
		}
	}
}

type spikePeerIdentity struct {
	StableID  string
	OwnerID   string
	SameOwner bool
}

func authorizeSpikePeer(resolve func(string) (*spikePeerIdentity, error), remoteAddr string) error {
	if resolve == nil {
		return errors.New("nil identity resolver")
	}
	id, err := resolve(remoteAddr)
	if err != nil {
		return err
	}
	if id == nil || id.StableID == "" || id.OwnerID == "" {
		return errors.New("unverified peer identity")
	}
	if !id.SameOwner {
		return errors.New("peer is not same-owner")
	}
	return nil
}

func pumpBidirectional(a, b net.Conn) {
	closeWrite := func(c net.Conn) {
		if cw, ok := c.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		closeWrite(b)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		closeWrite(a)
	}()
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// TestMeshRelaySpikeInProcessPrototypeGateAndBytePreservation exercises a
// minimal stdlib prototype of §3.1's accept loop under -race: inbound
// connections are gated by verified non-empty StableID/OwnerID + SameOwner
// (#1068) BEFORE any local target dial occurs, and authorized TCP streams
// preserve raw HTTP/SigV4 host+path+header bytes end-to-end.
func TestMeshRelaySpikeInProcessPrototypeGateAndBytePreservation(t *testing.T) {
	// Start a local loopback upstream that records the exact bytes received and
	// replies verbatim, simulating a loopback-bound SigV4 S3 endpoint.
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen upstream: %v", err)
	}
	defer upstreamLn.Close()

	receivedCh := make(chan []byte, 1)
	go func() {
		conn, err := upstreamLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		payload, err := io.ReadAll(conn)
		if err != nil {
			return
		}
		receivedCh <- payload
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK"))
	}()

	var currentResolver atomic.Value
	var localDialCount atomic.Int32

	relayLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen relay: %v", err)
	}
	defer relayLn.Close()

	var relayWG sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = relayLn.Close()
		relayWG.Wait()
	}()

	relayWG.Add(1)
	go func() {
		defer relayWG.Done()
		for {
			inConn, err := relayLn.Accept()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				return
			}
			relayWG.Add(1)
			go func(c net.Conn) {
				defer relayWG.Done()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				resFn, _ := currentResolver.Load().(func(string) (*spikePeerIdentity, error))
				if err := authorizeSpikePeer(resFn, c.RemoteAddr().String()); err != nil {
					_ = c.Close()
					return
				}
				localDialCount.Add(1)
				targetConn, err := net.DialTimeout("tcp", upstreamLn.Addr().String(), 2*time.Second)
				if err != nil {
					_ = c.Close()
					return
				}
				_ = targetConn.SetDeadline(time.Now().Add(5 * time.Second))
				pumpBidirectional(c, targetConn)
			}(inConn)
		}
	}()

	// 1. Unauthorized/unverified cases must close before dialing the local target.
	deniedCases := []struct {
		name string
		fn   func(string) (*spikePeerIdentity, error)
	}{
		{"resolver error", func(string) (*spikePeerIdentity, error) { return nil, errors.New("whois failed") }},
		{"nil identity", func(string) (*spikePeerIdentity, error) { return nil, nil }},
		{"empty StableID (#1068)", func(string) (*spikePeerIdentity, error) {
			return &spikePeerIdentity{StableID: "", OwnerID: "owner-1", SameOwner: true}, nil
		}},
		{"empty OwnerID (#1068)", func(string) (*spikePeerIdentity, error) {
			return &spikePeerIdentity{StableID: "node-1", OwnerID: "", SameOwner: true}, nil
		}},
		{"different owner", func(string) (*spikePeerIdentity, error) {
			return &spikePeerIdentity{StableID: "node-2", OwnerID: "owner-2", SameOwner: false}, nil
		}},
	}

	for _, tc := range deniedCases {
		currentResolver.Store(tc.fn)
		client, err := net.DialTimeout("tcp", relayLn.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatalf("%s: dial relay: %v", tc.name, err)
		}
		_ = client.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = client.Write([]byte("GET /bucket/secret HTTP/1.1\r\n\r\n"))
		buf := make([]byte, 16)
		n, rerr := client.Read(buf)
		_ = client.Close()
		if n != 0 || rerr == nil {
			t.Fatalf("%s: expected closed connection with 0 bytes, got n=%d err=%v", tc.name, n, rerr)
		}
		if got := localDialCount.Load(); got != 0 {
			t.Fatalf("%s: local target must not be dialed for unauthorized peer (dials=%d)", tc.name, got)
		}
	}

	// 2. Verified same-owner peer forwards SigV4-signed request bytes untouched.
	currentResolver.Store(func(string) (*spikePeerIdentity, error) {
		return &spikePeerIdentity{StableID: "node-1", OwnerID: "owner-1", SameOwner: true}, nil
	})

	sigV4Req := []byte("PUT /workspace-bucket/path%2Fwith%20spaces/blob.bin?partNumber=1&uploadId=abc HTTP/1.1\r\n" +
		"Host: 100.64.0.10:7870\r\n" +
		"X-Amz-Date: 20260711T120000Z\r\n" +
		"X-Amz-Content-Sha256: e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855\r\n" +
		"Authorization: AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/20260711/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=0123456789abcdef\r\n" +
		"Content-Length: 16\r\n\r\n" +
		"0123456789abcdef")

	client, err := net.DialTimeout("tcp", relayLn.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("authorized dial relay: %v", err)
	}
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Write(sigV4Req); err != nil {
		_ = client.Close()
		t.Fatalf("write sigv4 request: %v", err)
	}
	if cw, ok := client.(*net.TCPConn); ok {
		_ = cw.CloseWrite()
	}
	resp, err := io.ReadAll(client)
	_ = client.Close()
	if err != nil {
		t.Fatalf("read relay response: %v", err)
	}

	select {
	case gotReq := <-receivedCh:
		if !bytes.Equal(gotReq, sigV4Req) {
			t.Fatalf("upstream bytes mutated by relay:\ngot:  %q\nwant: %q", gotReq, sigV4Req)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for upstream to receive relayed request")
	}

	if !strings.HasPrefix(string(resp), "HTTP/1.1 200 OK") {
		t.Fatalf("unexpected relayed response: %q", resp)
	}
	if got := localDialCount.Load(); got != 1 {
		t.Fatalf("localDialCount = %d, want 1", got)
	}
}
