// cmd/provisioned_gateway.go
//
// Generic wiring that makes ANY provisioned, dynamically-ported module reachable
// by the AceTeam backend over the tsnet mesh (aceteam-ai/citadel-cli#447), driven
// entirely by the provisioned-service registry and the module's manifest
// gateway: block. Adding a new module requires ZERO changes here.
//
// The problem: only the status (:8080), terminal (:7860), and HTTPS gateway
// (:8443) servers bind a tsnet listener on the node VPN IP at startup. A
// provisioned module binds an auto-selected FREE host port that nothing on the
// tsnet stack listens on, so advertising http://<vpn-ip>:<module-port> hands the
// backend an unreachable address.
//
// The fix (gateway-route approach): the gateway already binds a tsnet listener on
// the node VPN IP. For each registered module it registers a stable route
// (gateway.ModuleRoutePath(prefix), i.e. /modules/<prefix>) with an EMPTY
// upstream; when the module is deployed on some host port, the route is pointed
// at 127.0.0.1:<port>. The backend then reaches the module at
// <scheme>://<vpn-ip>:<gateway-port>/modules/<prefix> and the gateway strips the
// prefix, forwarding to the module unchanged.
package cmd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/provisionedservice"
	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
)

// DefaultGatewayPort is the gateway's default HTTPS port (matches the
// --gateway-port default in cmd/work.go). Used only as a last-resort fallback
// when the persisted gateway facts file is absent (landmine b): the mesh URL for
// a provisioned module is otherwise read from the file the running `citadel work`
// gateway wrote, so a separate CLI/TUI process advertises the port/TLS the
// gateway actually serves rather than assuming this compile-time default.
const DefaultGatewayPort = 8443

// gatewayFactsFileName is the small node-state file the running gateway writes at
// startup so out-of-process callers (CLI/TUI) build the mesh URL from the ACTUAL
// port + TLS posture + cert path instead of assuming 8443/https (landmine b).
const gatewayFactsFileName = "gateway-facts.json"

// gatewayFacts is the persisted listener and TLS configuration the gateway
// serves. certPath lets the reachability probe trust the gateway's own
// self-signed cert (landmine a) rather than skipping verification. statusPort is
// the plaintext status server's port, used to build the cert_refresh_url the
// backend re-fetches the gateway cert from on rotation (it is served
// unauthenticated over the mesh by the status server, NOT the TLS gateway).
// controlPort is the running node's mTLS control listener port, which may
// differ from an out-of-process CLI's environment.
type gatewayFacts struct {
	Port        int    `json:"port"`
	UseTLS      bool   `json:"use_tls"`
	CertPath    string `json:"cert_path"`
	StatusPort  int    `json:"status_port,omitempty"`
	ControlPort int    `json:"control_port,omitempty"`
	// TerminalPort, VNCPort and EmbeddingPort are the loopback upstreams the
	// gateway proxies to. A separate process (the egress relay) refuses them as
	// the node's own service ports, so they are persisted with the rest.
	TerminalPort  int `json:"terminal_port,omitempty"`
	VNCPort       int `json:"vnc_port,omitempty"`
	EmbeddingPort int `json:"embedding_port,omitempty"`
	// MeshIP is the node's AceTeam Network IPv4 that the gateway and status
	// server bind. Persisted because an out-of-process CLI cannot ask the live
	// tsnet for it: the network state is held by the running `citadel work`
	// process, so meshIPv4() returns "" everywhere else. Without this a local
	// command cannot address its own node's control surface (#598).
	MeshIP string `json:"mesh_ip,omitempty"`
}

// provisionedStateDirOverride, when non-empty, replaces network.GetStateDir() as
// the base dir for the gateway-facts file and the provisioned-service registry.
// Tests set it to a temp dir so they never read/write the real node state (which
// GetStateDir resolves from machine-global config/pointer files that a unit test
// cannot cleanly isolate via env vars). Empty in production.
var provisionedStateDirOverride string

// provisionedStateDir returns the base dir for the gateway-facts file and the
// provisioned-service registry, honoring the test override.
func provisionedStateDir() string {
	if provisionedStateDirOverride != "" {
		return provisionedStateDirOverride
	}
	return network.GetStateDir()
}

// gatewayFactsPath is the persisted gateway-facts file inside the node state dir.
func gatewayFactsPath() string {
	return filepath.Join(provisionedStateDir(), gatewayFactsFileName)
}

// writeGatewayFacts persists the live gateway facts so out-of-process callers can
// build a reachable mesh URL and verify against the real cert. Best-effort: a
// write failure only degrades out-of-process URL accuracy to the compile-time
// fallback, it does not stop the gateway.
func writeGatewayFacts(f gatewayFacts) error {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	path := gatewayFactsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readGatewayFacts loads the persisted gateway facts, or (zero, false) when the
// file is absent/unreadable (the caller then uses the compile-time fallback).
func readGatewayFacts() (gatewayFacts, bool) {
	data, err := os.ReadFile(gatewayFactsPath())
	if err != nil {
		return gatewayFacts{}, false
	}
	var f gatewayFacts
	if err := json.Unmarshal(data, &f); err != nil {
		return gatewayFacts{}, false
	}
	if f.Port <= 0 {
		return gatewayFacts{}, false
	}
	return f, true
}

// provisionedRegistry returns the node's provisioned-service registry, backed by
// a file in the node state dir (the single source of truth for which modules are
// exposed and under which capability).
func provisionedRegistry() *provisionedservice.Registry {
	return provisionedservice.New(provisionedservice.DefaultPath(provisionedStateDir()))
}

// provisionedGatewayRef holds the live gateway server (for in-process route
// wiring) plus the facts needed to build the reachable mesh URL. It is set by
// setProvisionedServiceGateway when runWork starts the in-process gateway.
type provisionedGatewayRef struct {
	gw         *gateway.Server
	port       int    // the gateway's HTTPS/HTTP port (workGatewayPort)
	useTLS     bool   // false only when --gateway-no-tls
	certPath   string // path to the gateway's self-signed cert (empty when no-TLS)
	statusPort int    // the plaintext status server's port (cert_refresh_url source)
}

var (
	provisionedGatewayMu  sync.RWMutex
	provisionedGatewayCur *provisionedGatewayRef
)

// setProvisionedServiceGateway records the live gateway so provisioned-module
// deps can wire routes and compute reachable mesh URLs. Called from runWork after
// the gateway is created. Passing gw==nil clears it.
func setProvisionedServiceGateway(gw *gateway.Server, port int, useTLS bool, certPath string, statusPort int) {
	provisionedGatewayMu.Lock()
	defer provisionedGatewayMu.Unlock()
	if gw == nil {
		provisionedGatewayCur = nil
		return
	}
	provisionedGatewayCur = &provisionedGatewayRef{gw: gw, port: port, useTLS: useTLS, certPath: certPath, statusPort: statusPort}
}

// getProvisionedServiceGateway returns the current gateway ref, or nil.
func getProvisionedServiceGateway() *provisionedGatewayRef {
	provisionedGatewayMu.RLock()
	defer provisionedGatewayMu.RUnlock()
	return provisionedGatewayCur
}

// gatewayFactsForURL returns the port + TLS posture + cert path to use when
// building the mesh URL / reachability probe. Precedence: the live in-process
// gateway (exact facts), else the persisted facts file the running `citadel work`
// wrote (landmine b), else the compile-time default (8443, TLS on, no cert -> the
// probe cannot verify and must skip).
func gatewayFactsForURL() gatewayFacts {
	if ref := getProvisionedServiceGateway(); ref != nil {
		return gatewayFacts{Port: ref.port, UseTLS: ref.useTLS, CertPath: ref.certPath, StatusPort: ref.statusPort}
	}
	if f, ok := readGatewayFacts(); ok {
		return f
	}
	return gatewayFacts{Port: DefaultGatewayPort, UseTLS: true}
}

// gatewayRouteURL builds the mesh URL a module exposed under prefix is reachable
// at: <scheme>://<vpnIP>:<port>/modules/<prefix>. Pure so it is unit-testable.
// Returns "" for an empty vpnIP (off-mesh).
func gatewayRouteURL(useTLS bool, vpnIP string, port int, prefix string) string {
	if vpnIP == "" {
		return ""
	}
	scheme := "https"
	if !useTLS {
		scheme = "http"
	}
	return fmt.Sprintf("%s://%s:%d%s", scheme, vpnIP, port, gateway.ModuleRoutePath(prefix))
}

// moduleMeshAPIURL returns the reachable gateway-route mesh URL for the module
// exposed under the given prefix, or "" when the node is off-mesh. It is
// deterministic from the persisted gateway facts (port/TLS), so it is correct
// whether or not this exact process runs the gateway.
func moduleMeshAPIURL(prefix string) string {
	ip := meshIPv4()
	f := gatewayFactsForURL()
	return gatewayRouteURL(f.UseTLS, ip, f.Port, prefix)
}

// whatsappMeshAPIURL is WhatsApp's ProvisionDeps.MeshAPIURL: a thin closure over
// the generic moduleMeshAPIURL. The bridge host port is ignored (the backend
// reaches the module through the gateway route, not the raw port); the argument
// is kept to satisfy the MeshAPIURL(port) signature.
func whatsappMeshAPIURL(_ int) string {
	return moduleMeshAPIURL(whatsappGatewayPrefix)
}

// gatewayCertPEM reads the current gateway leaf cert PEM off disk (the same cert
// the running `citadel work` gateway serves on the mesh) so the backend can trust
// it out-of-band. It returns "" when the gateway runs --gateway-no-tls (no cert
// on disk / CertPath unknown) or the cert cannot be read -- an empty value tells
// the backend to fall back to plain http. The PEM is a PUBLIC leaf cert, safe to
// hand out; it is regenerated in place whenever the mesh IP changes
// (tlscert.sansMatch), so a read here always yields the current cert.
func gatewayCertPEM() string {
	f := gatewayFactsForURL()
	if !f.UseTLS || f.CertPath == "" {
		return ""
	}
	data, err := os.ReadFile(f.CertPath)
	if err != nil {
		return ""
	}
	return string(data)
}

// certRefreshURL builds the plaintext refresh URL the backend re-fetches the
// gateway cert from on rotation: http://<mesh-ip>:<status-port>/gateway-cert.pem.
// It uses the SAME mesh IP as the module api_url and the persisted status port.
// Returns "" when off-mesh or the status port is unknown (nothing to point at).
// The refresh channel is deliberately the PLAINTEXT status server, not the TLS
// gateway: the backend needs a bootstrap path that does not require already
// trusting the cert it is fetching.
func certRefreshURL() string {
	ip := meshIPv4()
	if ip == "" {
		return ""
	}
	f := gatewayFactsForURL()
	if f.StatusPort <= 0 {
		return ""
	}
	return fmt.Sprintf("http://%s:%d/gateway-cert.pem", ip, f.StatusPort)
}

// meshIPv4 resolves this node's mesh IPv4, priming the network singleton the
// same way meshAPIURL (cmd/whatsapp.go) does. Returns "" when off-mesh.
func meshIPv4() string {
	if !network.HasState() {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	network.VerifyOrReconnect(ctx)
	ip, err := network.GetGlobalIPv4()
	if err != nil || ip == "" {
		if st, serr := network.GetGlobalStatus(ctx); serr == nil && st.IPv4 != "" {
			return st.IPv4
		}
		return ""
	}
	return ip
}

// A module must never proxy back into this node's own listeners. During work
// startup the command flags cover the interval before the gateway reference is
// published. A separate CLI process also checks the running node's saved facts.
func validateModuleRoutePort(port int) error {
	local := ownServerPort(port)
	if !local && getProvisionedServiceGateway() == nil && ownServerCommand == "" {
		if facts, ok := readGatewayFacts(); ok {
			local = port == facts.Port || facts.StatusPort > 0 && port == facts.StatusPort ||
				facts.ControlPort > 0 && port == facts.ControlPort
		}
	}
	if local {
		return fmt.Errorf("module route port %d targets this node's status, control, or gateway listener: %w", port, errOwnServerTarget)
	}
	return nil
}

// exposeModuleGatewayRoute points the live gateway's /modules/<prefix> route at
// the module's loopback host port and records the deployment in the registry
// (so a later gateway restart or a separate process picks it up). It is the
// generic ProvisionDeps.ExposeGatewayRoute.
//
// When the gateway runs IN THIS PROCESS (the WHATSAPP_PROVISION worker path) the
// route is wired live and takes effect immediately. In the local CLI path
// (`citadel whatsapp up` without `citadel work` in the same process) there is no
// in-process gateway to update; the registry write is still made, and the running
// gateway's registry watcher (landmine c) picks it up without a restart. A nil
// ref is therefore NOT a hard failure here -- Provision's VerifyReachable step
// still runs, so if no gateway is reachable at all the provision fails loud.
func exposeModuleGatewayRoute(name, prefix, capability string, bridgePort int) error {
	if err := validateModuleRoutePort(bridgePort); err != nil {
		return err
	}
	// Persist the exposure first so any gateway (this process's or a separate
	// `citadel work`) can wire it. This is the single source of truth.
	if err := provisionedRegistry().Register(provisionedservice.Entry{
		Name:       name,
		Prefix:     prefix,
		Port:       bridgePort,
		Capability: capability,
	}); err != nil {
		return fmt.Errorf("record module %q in provisioned-service registry: %w", name, err)
	}

	ref := getProvisionedServiceGateway()
	if ref == nil {
		// No in-process gateway; the running gateway's watcher wires it from the
		// registry entry just written. Not an error.
		return nil
	}
	routePrefix := gateway.ModuleRoutePath(prefix)
	addr := fmt.Sprintf("127.0.0.1:%d", bridgePort)
	// Wire the live route. WireModuleRoute mutates the existing upstream (or
	// registers a new live handler if the route did not exist at Start) rather
	// than replacing the upstream object the running proxy handler closed over --
	// replacing it would orphan the update and leave the route on the old port
	// until a restart (#449).
	if err := ref.gw.WireModuleRoute(routePrefix, addr, true); err != nil {
		return fmt.Errorf("wire module gateway route %s -> %s: %w", routePrefix, addr, err)
	}
	return nil
}

// exposeWhatsAppGatewayRoute is WhatsApp's ProvisionDeps.ExposeGatewayRoute: a
// thin closure over the generic exposeModuleGatewayRoute with WhatsApp's manifest
// defaults.
func exposeWhatsAppGatewayRoute(bridgePort int) error {
	return exposeModuleGatewayRoute(whatsapp.ServiceName, whatsappGatewayPrefix, whatsappGatewayCapability, bridgePort)
}

// registerProvisionedModuleRoutes registers a /modules/<prefix> route on gw for
// EVERY module recorded in the provisioned-service registry, wiring the route to
// the module's persisted port when known. Called from runWork when the gateway is
// built so a module provisioned by a PRIOR process (or a prior worker run) is
// exposed immediately on gateway (re)start. Returns the entries it registered so
// the caller can print them in the route table.
//
// The WhatsApp bridge predates the registry, so this also self-heals: if the
// bridge is deployed (its env file carries BRIDGE_PORT) but has no registry entry
// yet, it is registered here with WhatsApp's manifest defaults so existing
// deployments keep working without any manual migration.
func registerProvisionedModuleRoutes(gw *gateway.Server) []provisionedservice.Entry {
	backfillWhatsAppRegistryEntry()

	entries, err := provisionedRegistry().List()
	if err != nil {
		Log("provisioned-service registry read failed: %v", err)
		return nil
	}
	wired := make([]provisionedservice.Entry, 0, len(entries))
	for _, e := range entries {
		if e.Port > 0 {
			if err := validateModuleRoutePort(e.Port); err != nil {
				Log("module %q route not restored: %v", e.Name, err)
				continue
			}
		}
		routePrefix := gateway.ModuleRoutePath(e.Prefix)
		gw.AddUpstream(routePrefix, &gateway.Upstream{StripPrefix: true})
		if e.Port > 0 {
			_ = gw.SetUpstreamAddress(routePrefix, fmt.Sprintf("127.0.0.1:%d", e.Port))
		}
		wired = append(wired, e)
	}
	return wired
}

// backfillWhatsAppRegistryEntry ensures a deployed-but-unregistered WhatsApp
// bridge (from before the registry existed) gets a registry entry with the
// WhatsApp manifest defaults, so existing deployments are exposed after upgrade
// without any operator action. No-op when the bridge is not deployed or already
// registered.
func backfillWhatsAppRegistryEntry() {
	servicesDir, err := servicesDirForNode()
	if err != nil {
		return
	}
	if !whatsapp.IsDeployed(servicesDir) {
		return
	}
	reg := provisionedRegistry()
	if _, found := reg.CapabilityForPrefix(whatsappGatewayPrefix); found {
		return // already registered
	}
	env, err := whatsapp.LoadEnv(servicesDir)
	if err != nil {
		return
	}
	// Require an EXPLICIT persisted BRIDGE_PORT. Do NOT fall back to
	// whatsapp.DefaultPort (8080) here: 8080 is citadel's own status listener, so
	// wiring a route to it on an old deployment that never persisted BRIDGE_PORT
	// would misroute the module route into the status server.
	port := explicitBridgePort(env)
	if port <= 0 {
		return
	}
	_ = reg.Register(provisionedservice.Entry{
		Name:       whatsapp.ServiceName,
		Prefix:     whatsappGatewayPrefix,
		Port:       port,
		Capability: whatsappGatewayCapability,
	})
}

// explicitBridgePort returns the bridge's persisted BRIDGE_PORT, or 0 when the
// env file does not carry one. Unlike portFromEnv it never defaults to
// whatsapp.DefaultPort (8080 = citadel's own status port), so a route is only
// wired to a port the deployment actually chose.
func explicitBridgePort(env map[string]string) int {
	v := env["BRIDGE_PORT"]
	if v == "" {
		return 0
	}
	var p int
	if _, err := fmt.Sscanf(v, "%d", &p); err == nil && p > 0 {
		return p
	}
	return 0
}

// watchProvisionedRegistry polls the registry file and registers/wires any module
// that appears (or whose port changes) while the gateway is already running
// (landmine c: a module provisioned via the CLI while `citadel work` is up would
// otherwise never get wired until a restart). A lightweight poll is used rather
// than a file-watch dependency: the registry changes rarely and the poll is cheap
// (a small JSON read). It exits when ctx is cancelled.
func watchProvisionedRegistry(ctx context.Context, gw *gateway.Server, onChange func(provisionedservice.Entry)) {
	reg := provisionedRegistry()
	known := map[string]int{}                  // prefix -> wired port
	refused := map[string]moduleRouteRefusal{} // prefix -> last refused entry
	// Seed with what registerProvisionedModuleRoutes already wired at startup.
	if entries, err := reg.List(); err == nil {
		for _, e := range entries {
			known[e.Prefix] = e.Port
		}
	}
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			entries, err := reg.List()
			if err != nil {
				continue
			}
			wireChangedProvisionedRoutes(gw, known, refused, entries, onChange)
		}
	}
}

type moduleRouteRefusal struct {
	name string
	port int
}

func newlyRefusedModuleRoute(refused map[string]moduleRouteRefusal, e provisionedservice.Entry) bool {
	entry := moduleRouteRefusal{name: e.Name, port: e.Port}
	if refused[e.Prefix] == entry {
		return false
	}
	refused[e.Prefix] = entry
	return true
}

// wireChangedProvisionedRoutes wires every new or changed registry entry. The
// onChange hook fires once for each such entry, including one whose route was
// refused, so a consumer (the integration monitor) can react to a newly
// provisioned module without polling the registry itself.
func wireChangedProvisionedRoutes(gw *gateway.Server, known map[string]int, refused map[string]moduleRouteRefusal, entries []provisionedservice.Entry, onChange func(provisionedservice.Entry)) {
	for _, e := range entries {
		prev, seen := known[e.Prefix]
		if seen && prev == e.Port {
			delete(refused, e.Prefix)
			continue
		}
		// A refused entry is only reported when it becomes newly refused, so a
		// permanently-refused route does not fire the hook on every poll.
		// WireModuleRoute mutates the existing upstream captured by the live
		// proxy handler, so a port change takes effect without a restart.
		if e.Port > 0 {
			if err := validateModuleRoutePort(e.Port); err != nil {
				if newlyRefusedModuleRoute(refused, e) {
					Log("module %q route not rewired: %v", e.Name, err)
					if onChange != nil {
						onChange(e)
					}
				}
				continue
			}
			delete(refused, e.Prefix)
			routePrefix := gateway.ModuleRoutePath(e.Prefix)
			if err := gw.WireModuleRoute(routePrefix, fmt.Sprintf("127.0.0.1:%d", e.Port), true); err == nil {
				Log("gateway picked up provisioned module %q on /modules/%s -> 127.0.0.1:%d", e.Name, e.Prefix, e.Port)
			}
		}
		known[e.Prefix] = e.Port
		if onChange != nil {
			onChange(e)
		}
	}
}

// verifyModuleReachable confirms the backend-facing api_url is reachable from
// this node's own mesh identity by GETting the module root through it. It is the
// generic ProvisionDeps.VerifyReachable.
//
// Landmine a: it does NOT use InsecureSkipVerify. The gateway serves a self-signed
// cert; a correctly-configured consumer verifies TLS against it. So this probe
// mirrors that consumer -- it loads the gateway's own cert (from the persisted
// facts) into a CA pool and verifies against it (ServerName = the node VPN IP).
// If verification fails, it fails loud, matching what the real backend would see.
// (Only when the gateway runs --gateway-no-tls does the URL become http and no
// verification is needed.) The remaining BACKEND-SIDE dependency -- the backend
// must trust this same cert (or the node runs --gateway-no-tls) -- is flagged in
// the PR, not papered over.
func verifyModuleReachable(ctx context.Context, apiURL string) error {
	client, err := meshVerifyingClient()
	if err != nil {
		return fmt.Errorf("build reachability client: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/", nil)
	if err != nil {
		return fmt.Errorf("build reachability request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s/: %w", apiURL, err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	// A 502 from the gateway means the route has no live upstream (the exact
	// failure we guard against). Any 5xx is treated as unreachable.
	if resp.StatusCode >= 500 {
		return fmt.Errorf("reachability probe to %s/ returned HTTP %d (module not exposed on the mesh)", apiURL, resp.StatusCode)
	}
	return nil
}

// verifyBridgeReachable is WhatsApp's ProvisionDeps.VerifyReachable: an alias for
// the generic verifyModuleReachable.
func verifyBridgeReachable(ctx context.Context, apiURL string) error {
	return verifyModuleReachable(ctx, apiURL)
}

// meshVerifyingClient builds an HTTP client whose TLS config VERIFIES the
// gateway's self-signed cert (landmine a), loaded from the persisted gateway
// facts, instead of skipping verification. When the gateway runs without TLS
// (no cert on disk) a plain client is returned (the URL is http). When TLS is on
// but the cert cannot be loaded, it returns an error rather than silently
// skipping verification -- a false-green must never re-enter here.
func meshVerifyingClient() (*http.Client, error) {
	f := gatewayFactsForURL()
	if !f.UseTLS {
		return &http.Client{Timeout: 10 * time.Second}, nil
	}
	if f.CertPath == "" {
		return nil, fmt.Errorf("gateway TLS is on but its certificate path is unknown (is `citadel work` running with the gateway?); cannot verify reachability without trusting the gateway cert")
	}
	pem, err := os.ReadFile(f.CertPath)
	if err != nil {
		return nil, fmt.Errorf("read gateway cert %s: %w", f.CertPath, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("gateway cert %s is not valid PEM", f.CertPath)
	}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				ServerName: meshIPv4(), // the SAN the gateway cert carries for the mesh
				MinVersion: tls.VersionTLS12,
			},
		},
	}, nil
}
