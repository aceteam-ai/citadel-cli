package status

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/desktop"
	"github.com/aceteam-ai/citadel-cli/internal/resmon"
	"github.com/aceteam-ai/citadel-cli/internal/terminal"
	"github.com/aceteam-ai/citadel-cli/services"
)

// RouteRegistrar is a callback that registers HTTP routes on the status server's
// mux with the given auth middleware. This avoids circular imports between the
// status package and feature packages (e.g., provision).
type RouteRegistrar func(mux *http.ServeMux, authMiddleware func(http.HandlerFunc) http.HandlerFunc)

// Server provides an HTTP server for node status queries.
// This enables on-demand queries from the AceTeam control plane.
type Server struct {
	collector      *Collector
	port           int
	httpServer     *http.Server
	version        string
	tokenValidator terminal.TokenValidator
	orgID          string
	enableDesktop  bool
	// desktopAllowed rechecks the live Desktop grant on every direct API request.
	desktopAllowed func() bool
	// passcodeVerifier, when non-nil, adds the per-node passcode gate on top of
	// the token check for the desktop endpoints (/api/screenshot, /api/actions)
	// (aceteam#6524). These serve the operator's screen/input directly over the
	// mesh, so a valid org token is not sufficient: the caller must also hold the
	// node passcode. Nil leaves behavior unchanged (token-only). Fails closed.
	passcodeVerifier func(pin string) bool

	// gatewayCertPath is the on-disk path to the gateway's self-signed leaf cert
	// PEM. When set, the status server serves it unauthenticated at
	// GET /gateway-cert.pem so the backend can fetch (and re-fetch on rotation)
	// the cert it must trust to reach this node's TLS gateway. Empty means the
	// gateway runs without TLS (--gateway-no-tls), in which case the endpoint
	// returns 204 No Content to signal "use plain http".
	gatewayCertPath string

	// agent provides the data/actions backing the /agent/* introspection &
	// control endpoints (issue #236). Nil disables those routes.
	agent *AgentProviders

	// selfMeshIPs backs requireSelfOrigin; see ServerConfig.SelfMeshIPs.
	selfMeshIPs func() []netip.Addr

	// routeRegistrars are callbacks registered via AddRouteRegistrar that
	// install additional routes (e.g., provisioning API) during Start.
	routeRegistrars []RouteRegistrar

	// controlRouteRegistrars install routes on the mTLS control listener's mux
	// (buildControlMux) with requireCoordinator; see AddControlRouteRegistrar.
	controlRouteRegistrars []RouteRegistrar

	// extraRoutes is called during Start() to register additional HTTP routes.
	extraRoutes func(mux *http.ServeMux)
	// extraListeners are additional net.Listeners the server will also serve on
	// (e.g., a tsnet VPN listener). Added via AddListener before Start.
	extraListeners []net.Listener

	// caVerifier, when set, gates the MUTATING control endpoints (SSH-key
	// injection) behind a fabric-CA-signed coordinator client certificate over
	// mTLS (issue #5028). Nil means the mutating endpoints are refused on every
	// listener (fail closed) -- they are NEVER served over the plaintext,
	// VPN-origin-trusting path anymore.
	caVerifier *FabricCAVerifier
	// controlPort is the port for the dedicated mTLS control listener that serves
	// the mutating endpoints. Only used when caVerifier and controlServerCert are
	// both set.
	controlPort int
	// controlServerCert is the TLS server certificate the control listener
	// presents. The caller (coordinator) authenticates the node out-of-band (mesh
	// + gateway cert), so a self-signed server cert is sufficient here -- the
	// load-bearing check is the CLIENT cert the node verifies.
	controlServerCert *tls.Certificate
	// controlHTTPServer is the running control server (set during Start) so
	// shutdown can close it alongside the plaintext server.
	controlHTTPServer   *http.Server
	controlTLSMu        sync.Mutex
	controlTLSListeners int
	controlTLSReport    *ControlTLSReport
	// extraControlListeners are additional net.Listeners (e.g., a tsnet VPN
	// listener) the mTLS control server will also serve on. Added via
	// AddControlListener before Start.
	extraControlListeners []net.Listener

	// sshDeployAllowed backs the operator SSH permission on the control
	// listener's /ssh/authorized-keys; see ServerConfig.SSHDeployAllowed.
	sshDeployAllowed func() bool

	// bindLAN opts the local status and control listeners into all interfaces;
	// the default is loopback only (see bindAddrForPort).
	bindLAN bool
	// peerVerifier backs requireAgentCaller's verified-mesh-identity branch.
	peerVerifier     PeerVerifier
	readPeerVerifier PeerVerifier
	// meshPeers backs the loopback-only /mesh/peers route; nil leaves the
	// route unregistered.
	meshPeers MeshPeersProvider
}

// ServerConfig holds configuration for the status server.
type ServerConfig struct {
	Port           int                     // HTTP server port (default: 8080)
	Version        string                  // Citadel version string
	TokenValidator terminal.TokenValidator // Optional: enables authenticated desktop endpoints
	OrgID          string                  // Required when TokenValidator is set
	EnableDesktop  bool                    // When true AND TokenValidator is set, registers /api/screenshot and /api/actions
	DesktopAllowed func() bool             // Live Desktop permission check; nil refuses direct desktop requests

	// PasscodeVerifier, when non-nil, adds the per-node passcode gate to the
	// desktop endpoints on top of the token check (aceteam#6524). See the
	// Server.passcodeVerifier field. Nil leaves behavior token-only.
	PasscodeVerifier func(pin string) bool

	// Agent, when set, registers the /agent/* introspection & control
	// endpoints (issue #236). registerAgentRoutes decides which listener and
	// gate each one gets.
	Agent *AgentProviders

	// SelfMeshIPs returns this node's own AceTeam Network addresses. It backs
	// requireSelfOrigin (citadel-cli#1318), which admits a request only when
	// its source IP is one of them. Nil, an error, or an empty result refuses
	// every self-origin route (fail closed).
	SelfMeshIPs func() []netip.Addr

	// ExtraRoutes, when set, is called during Start() to register additional
	// HTTP routes on the status server's mux. This allows external packages
	// (e.g., workflow) to add endpoints without modifying the status package.
	ExtraRoutes func(mux *http.ServeMux)

	// GatewayCertPath is the on-disk path to the gateway's self-signed leaf cert
	// PEM. When non-empty, GET /gateway-cert.pem serves that PEM unauthenticated
	// (a public leaf cert is safe to hand out) so the backend can fetch the cert
	// it must trust to reach this node's TLS gateway, and re-fetch it on rotation.
	// Empty means the gateway has no TLS cert (--gateway-no-tls); the endpoint
	// then returns 204 No Content to tell the backend to use plain http.
	GatewayCertPath string

	// CAVerifier, when set, enables the dedicated mTLS control listener that
	// serves the MUTATING control endpoints (SSH-key injection) gated by a
	// fabric-CA-signed coordinator client certificate (issue #5028). When nil,
	// those endpoints are refused everywhere (fail closed).
	CAVerifier *FabricCAVerifier
	// ControlPort is the port for the mTLS control listener (default:
	// DefaultControlPort). Only used when CAVerifier and ControlServerCert are
	// both set.
	ControlPort int
	// ControlServerCert is the TLS server certificate the control listener
	// presents. Required (together with CAVerifier) to start the control listener.
	ControlServerCert *tls.Certificate

	// SSHDeployAllowed reports, per request, whether the node operator's SSH
	// permission currently admits SSH-key deployment on the control listener.
	// It runs after requireCoordinator. Nil refuses every request (fail
	// closed); the caller is expected to read the live permissions strictly so
	// an unreadable or damaged file also refuses.
	SSHDeployAllowed func() bool

	// BindLAN is the explicit operator opt-in to serve the local status and
	// control listeners on every interface. Default false: loopback only, with
	// mesh reachability coming from AddListener/AddControlListener. Start logs
	// the opt-in loudly. It does not change either listener's authentication.
	BindLAN bool

	// PeerVerifier reports whether the mesh peer behind remoteAddr is a
	// verified, same-owner device (see PeerVerifier). Nil refuses every mesh
	// caller on the read-only /agent/* routes (fail closed); loopback and a
	// valid org token are unaffected.
	PeerVerifier     PeerVerifier
	ReadPeerVerifier PeerVerifier // Verified same-owner or allowlisted platform peer for status reads

	// MeshPeers, when set, registers GET /mesh/peers on the plaintext
	// listener, admitting only direct loopback callers. It reports this
	// process's own mesh sessions (name, address, online, WireGuard
	// protocol), which a separate CLI process cannot observe.
	MeshPeers MeshPeersProvider
}

// DefaultControlPort is the default port for the mTLS control listener. It is
// defined in the services port registry (a port owned by a citadel-internal
// process must never be hardcoded here) and deliberately distinct from the
// HTTPS gateway's 8443: both listeners bind the same mesh IP, and when they
// shared 8443 the control listener won the bind and the gateway silently
// degraded to LAN-only, taking /vnc, /terminal, and /modules/* off the mesh
// fleet-wide (#504).
const DefaultControlPort = services.ControlMTLSPort

// NewServer creates a new status HTTP server.
func NewServer(cfg ServerConfig, collector *Collector) *Server {
	if cfg.Port == 0 {
		cfg.Port = 8080
	}
	if cfg.ControlPort == 0 {
		cfg.ControlPort = DefaultControlPort
	}
	return &Server{
		collector:         collector,
		port:              cfg.Port,
		version:           cfg.Version,
		tokenValidator:    cfg.TokenValidator,
		orgID:             cfg.OrgID,
		enableDesktop:     cfg.EnableDesktop,
		desktopAllowed:    cfg.DesktopAllowed,
		passcodeVerifier:  cfg.PasscodeVerifier,
		agent:             cfg.Agent,
		selfMeshIPs:       cfg.SelfMeshIPs,
		extraRoutes:       cfg.ExtraRoutes,
		gatewayCertPath:   cfg.GatewayCertPath,
		caVerifier:        cfg.CAVerifier,
		controlPort:       cfg.ControlPort,
		controlServerCert: cfg.ControlServerCert,
		sshDeployAllowed:  cfg.SSHDeployAllowed,
		bindLAN:           cfg.BindLAN,
		peerVerifier:      cfg.PeerVerifier,
		readPeerVerifier:  cfg.ReadPeerVerifier,
		meshPeers:         cfg.MeshPeers,
	}
}

// AddListener registers an additional net.Listener that the server will also
// serve on when Start is called. This enables dual-listen on both LAN and VPN
// interfaces. Must be called before Start.
func (s *Server) AddListener(ln net.Listener) {
	s.extraListeners = append(s.extraListeners, ln)
}

// AddControlListener registers an additional net.Listener that the mTLS control
// server will also serve on (e.g., a tsnet VPN listener so the coordinator can
// reach the control endpoints over the mesh). The listener is TLS-wrapped by the
// control server; pass a raw TCP/tsnet listener. Must be called before Start.
func (s *Server) AddControlListener(ln net.Listener) {
	s.extraControlListeners = append(s.extraControlListeners, ln)
}

// controlEnabled reports whether the mTLS control listener can be started: it
// requires both a fabric CA verifier (to authenticate/authorize callers) and a
// server certificate (to present on the TLS handshake). Absent either, the
// mutating control endpoints are refused everywhere (fail closed).
func (s *Server) controlEnabled() bool {
	return s.caVerifier != nil && s.controlServerCert != nil
}

// handleSSHMovedToControl is the fail-closed stub left on the PLAINTEXT status
// listener where /ssh/authorized-keys used to be served under requireVPNOrAuth.
// It never writes keys. It returns 403 with a pointer to the mTLS control
// listener so a legitimate coordinator discovers the new requirement, while a
// cross-org mesh caller is simply denied.
func (s *Server) handleSSHMovedToControl(w http.ResponseWriter, r *http.Request) {
	msg := "SSH key deployment requires a coordinator mTLS client certificate on the control listener"
	if s.controlEnabled() {
		msg = fmt.Sprintf("%s (port %d)", msg, s.controlPort)
	}
	writeJSONError(w, msg, http.StatusForbidden)
}

// requireSSHPermission refuses with a fixed 403 unless sshDeployAllowed
// reports true for this request. A nil callback refuses.
func (s *Server) requireSSHPermission(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.sshDeployAllowed == nil || !s.sshDeployAllowed() {
			writeJSONError(w, "SSH key deployment is disabled on this node by its permission toggle", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// buildControlMux constructs the multiplexer for the dedicated mTLS control
// listener. Only MUTATING control endpoints live here, each gated by
// requireCoordinator (a verified fabric-CA-signed coordinator client cert). The
// caller must ensure s.controlEnabled() is true before serving this mux.
func (s *Server) buildControlMux() *http.ServeMux {
	mux := http.NewServeMux()
	// Liveness probe (still requires the mTLS handshake to reach, but no identity
	// check) so a coordinator can confirm the control listener is up.
	mux.HandleFunc("/ping", s.handlePing)
	// SSH-key injection: coordinator identity, then the operator's live SSH
	// permission.
	mux.HandleFunc("/ssh/authorized-keys", s.caVerifier.requireCoordinator(s.requireSSHPermission(s.handleSSHAuthorizedKeys)))
	// Feature-package mutating routes (e.g. /workflow/run), each handed the
	// coordinator-identity gate rather than the VPN-origin one.
	for _, reg := range s.controlRouteRegistrars {
		reg(mux, s.caVerifier.requireCoordinator)
	}
	// /agent/* introspection and control: the coordinator-facing copy.
	s.registerAgentControlRoutes(mux, s.caVerifier.requireCoordinator)
	return mux
}

// AddRouteRegistrar registers a callback that will be invoked during Start to
// install additional HTTP routes on the server's PLAINTEXT mux. The callback
// receives requireAgentCaller (a verified same-owner mesh identity or a valid
// org token), never mesh origin alone (citadel-cli#1318). Routes that mutate
// state or read node content belong on AddControlRouteRegistrar instead.
// Must be called before Start.
func (s *Server) AddRouteRegistrar(reg RouteRegistrar) {
	s.routeRegistrars = append(s.routeRegistrars, reg)
}

// AddControlRouteRegistrar registers a callback that installs MUTATING routes on
// the mTLS control listener, receiving requireCoordinator as its middleware. Use
// it, not AddRouteRegistrar, for any endpoint that must not trust mesh origin.
// When the control listener is not enabled the routes are never served (fail
// closed), so the feature package must also stub the plaintext path.
// Must be called before Start.
func (s *Server) AddControlRouteRegistrar(reg RouteRegistrar) {
	s.controlRouteRegistrars = append(s.controlRouteRegistrars, reg)
}

// buildMux constructs the HTTP route multiplexer for the server, registering
// all enabled endpoints based on the server's configuration. It reads config
// fields but mutates no shared Server state, so it can be invoked synchronously
// from both Start and tests without introducing data races.
func (s *Server) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", s.handlePing)
	mux.HandleFunc("/status", s.requireStatusRead(s.handleStatus))
	mux.HandleFunc("/worker", s.requireStatusRead(s.handleWorker))
	if s.meshPeers != nil {
		mux.HandleFunc("/mesh/peers", requireLoopbackDirect(s.handleMeshPeers))
	}
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/services", s.requireStatusRead(s.handleServices))
	mux.HandleFunc("/resources", s.requireStatusRead(s.handleResources))

	// Publish the gateway's self-signed leaf cert so the backend can trust it
	// out-of-band (and re-fetch on rotation). Served unauthenticated over the
	// plaintext status server so it is a bootstrap channel that does not require
	// already trusting the cert being fetched. A public leaf cert is safe to hand
	// out. Returns 204 when the gateway runs without TLS.
	mux.HandleFunc("/gateway-cert.pem", s.handleGatewayCert)

	if s.tokenValidator != nil && s.enableDesktop {
		mux.HandleFunc("/api/screenshot", s.requireAuth(s.handleScreenshot))
		mux.HandleFunc("/api/actions", s.requireAuth(s.handleActions))
	}

	// SSH key deployment is a MUTATING, host-takeover-capable endpoint. It is no
	// longer served over this plaintext, VPN-origin-trusting listener (issue
	// #5028): mesh origin is not an identity, so any node on the flat mesh could
	// inject a key. It now lives ONLY on the dedicated mTLS control listener,
	// gated by a coordinator client certificate (see buildControlMux). Here we
	// register a fail-closed stub so the old path refuses with a clear signal
	// instead of silently 404ing or, worse, still writing keys.
	mux.HandleFunc("/ssh/authorized-keys", s.handleSSHMovedToControl)

	// Agent introspection & control endpoints (issue #236). Verified callers
	// only; the content-reading and mutating ones live on the control listener
	// (see registerAgentRoutes). No-op when no providers were supplied.
	s.registerAgentRoutes(mux)

	// Invoke registered route registrars (e.g., provisioning API).
	for _, reg := range s.routeRegistrars {
		reg(mux, s.requireAgentCaller)
	}

	// Allow external packages to register extra routes (e.g., workflow API).
	if s.extraRoutes != nil {
		s.extraRoutes(mux)
	}

	return mux
}

// Start begins listening for HTTP requests.
// This method blocks until the context is cancelled.
func (s *Server) Start(ctx context.Context) error {
	mux := s.buildMux()
	s.httpServer = &http.Server{
		Addr:         s.bindAddr(),
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
	}
	if s.bindLAN {
		log.Printf("[status] WARNING: plaintext status listener bound to ALL interfaces (%s) by operator opt-in; "+
			"status reads require verified peer identity or an org token. "+
			"Remove the LAN bind opt-in to return to loopback + mesh only", s.httpServer.Addr)
	} else {
		log.Printf("[status] plaintext status listener bound to %s (loopback; mesh listener added separately)", s.httpServer.Addr)
	}

	// Start server in goroutine
	errChan := make(chan error, 1)
	go func() {
		if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errChan <- err
		}
	}()

	// Serve on any extra listeners (e.g., tsnet VPN)
	for _, ln := range s.extraListeners {
		ln := ln // capture loop variable
		log.Printf("[status] also listening on %s (VPN)", ln.Addr().String())
		go func() {
			if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Printf("[status] VPN listener error: %v", err)
			}
		}()
	}

	// Start the dedicated mTLS control listener for mutating endpoints (#5028).
	// When it is not enabled, the mutating endpoints stay refused everywhere
	// (fail closed) via the plaintext stub.
	s.startControlServer()
	defer func() {
		if s.controlHTTPServer != nil {
			_ = s.controlHTTPServer.Close()
		}
	}()

	// Wait for context cancellation or server error
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if s.controlHTTPServer != nil {
			_ = s.controlHTTPServer.Shutdown(shutdownCtx)
		}
		return s.httpServer.Shutdown(shutdownCtx)
	case err := <-errChan:
		return err
	}
}

// startControlServer starts the mTLS control listener (issue #5028) when a fabric
// CA verifier and server certificate are configured. The listener requires a
// coordinator client certificate (RequireAndVerifyClientCert against the fabric
// CA) at the TLS handshake; mutating handlers additionally verify the coordinator
// SAN identity. Serves on a local TCP port plus any listeners added via
// AddControlListener (e.g., the tsnet VPN listener). No-op (fail closed) when the
// control listener is not enabled.
func (s *Server) startControlServer() {
	if !s.controlEnabled() {
		log.Printf("[status] mTLS control listener DISABLED: SSH-key injection and other " +
			"mutating control endpoints are refused (no fabric CA verifier / server cert configured)")
		return
	}

	cert, report := freezeControlCertificate(*s.controlServerCert)
	tlsConfig := s.caVerifier.ServerTLSConfig(cert)
	s.controlHTTPServer = &http.Server{
		Addr:         s.bindAddrForPort(s.controlPort),
		Handler:      s.buildControlMux(),
		TLSConfig:    tlsConfig,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
	}

	// Bind before recording loaded evidence. A failure here (e.g. the control port
	// is occupied) must NOT tear down the read-only status server -- it only means
	// the mutating endpoints stay refused (fail closed), so we log and move on
	// rather than propagating to the status server's fatal error path.
	if ln, err := net.Listen("tcp", s.controlHTTPServer.Addr); err != nil {
		log.Printf("[status] mTLS control listener bind error (mutating endpoints refused): %v", err)
	} else {
		if s.bindLAN {
			log.Printf("[status] WARNING: mTLS control listener on %s (ALL interfaces by operator opt-in; coordinator client cert required)", s.controlHTTPServer.Addr)
		} else {
			log.Printf("[status] mTLS control listener on %s (loopback; coordinator client cert required)", s.controlHTTPServer.Addr)
		}
		go s.serveControlListener(ln, tlsConfig, report)
	}

	// Serve the same mTLS control server on any extra (e.g., VPN) listeners.
	for _, ln := range s.extraControlListeners {
		log.Printf("[status] mTLS control listener also on %s (VPN)", ln.Addr().String())
		go s.serveControlListener(ln, tlsConfig, report)
	}
}

// bindAddr owns the plaintext listener's bind. Both local listeners share
// bindAddrForPort; their mesh listeners are added separately.
func (s *Server) bindAddr() string {
	return s.bindAddrForPort(s.port)
}

func (s *Server) bindAddrForPort(port int) string {
	if s.bindLAN {
		return fmt.Sprintf(":%d", port)
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// Port returns the port the server is configured to listen on.
func (s *Server) Port() int {
	return s.port
}

// handleStatus returns the full node status.
// GET /status
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	status, err := s.collector.Collect()
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to collect status: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

// WorkerEnvelope is the /worker response body. It deliberately reuses the field
// name and shape /status uses for the same block, so one parser reads either
// endpoint and a caller can fall back from /worker to /status without a second
// decoder.
type WorkerEnvelope struct {
	Role   string          `json:"role,omitempty"`
	Worker *WorkerLiveness `json:"worker,omitempty"`
}

// handleWorker returns cached startup role and worker liveness without probes.
// GET /worker
//
// It exists because /status runs a full collection (docker stats across every
// running service, plus nvidia-smi), which on a busy gateway node takes about as
// long as any caller's patience. Reading a single cached field should not be
// coupled to that sweep: `citadel status` was reporting the pub/sub transport as
// "unknown" on healthy nodes because its probe raced the collection
// (citadel-cli#735). The liveness block is assembled from an in-memory snapshot
// and a live accessor on the API client, so this handler shells out to nothing.
//
// Auth posture is the same as /status on this listener. The
// body is a strict subset of what /status serves,
// so this adds a route, not an exposure.
//
// A 404 from this route is load-bearing elsewhere: it is what a newer
// `citadel status` branches on to detect a worker predating the route (see
// probeWorkerPubSubTransport in cmd/status.go), so this handler must never emit
// 404 for any other reason. A server built without a liveness provider therefore
// answers 200 with the block absent. No production path reaches that: the only
// status.NewServer call site is in cmd/work.go, and both collector constructions
// there pass the worker liveness closure. It is a guarantee for constructions
// that wire no provider, not a case that fires today.
func (s *Server) handleWorker(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var live *WorkerLiveness
	var role string
	if s.collector != nil {
		live = s.collector.WorkerLivenessSnapshot()
		role = s.collector.role
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(WorkerEnvelope{Role: role, Worker: live})
}

// handleHealth returns a simple health check response.
// GET /health
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Determine overall health based on collector status
	healthStatus := HealthStatusOK

	// Could add more sophisticated health checking here:
	// - Check if critical services are running
	// - Check if GPU is overheating
	// - Check if disk is nearly full

	resp := HealthResponse{
		Status:  healthStatus,
		Version: s.version,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleServices returns only the services section of the status.
// GET /services
func (s *Server) handleServices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	status, err := s.collector.Collect()
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to collect status: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"services": status.Services,
	})
}

// handleResources returns the full resource-consumer snapshot: every GPU
// compute process (managed and unmanaged), attributed VRAM/RSS, and a
// reclaimable flag for heavy-idle unmanaged consumers (issue #427). This is
// what lets the fabric answer "is this node's GPU actually free?" without SSH,
// including the leftover test/dev services (#421's tei-gte leftover) that
// citadel doesn't own and previously couldn't see.
// GET /resources
func (s *Server) handleResources(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	snapshot := resmon.Collect(ctx)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(snapshot)
}

// handlePing returns a lightweight pong response for health checks.
// GET /ping
// This is useful since ICMP ping doesn't work with userspace networking.
func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status":    "pong",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	})
}

// handleGatewayCert serves the gateway's current self-signed leaf cert PEM so the
// backend can trust it out-of-band and re-fetch it after a rotation.
// GET /gateway-cert.pem
//
// Unauthenticated by design: the response is a PUBLIC leaf cert (safe to hand
// out), and this is the bootstrap/refresh channel the backend uses BEFORE it
// trusts the cert, so it must not require the very trust it establishes. It reads
// the current PEM from disk on every request so a rotated cert (the gateway
// regenerates it in place when the mesh IP changes) is always served fresh.
//
// Returns 204 No Content when the gateway has no TLS cert (--gateway-no-tls),
// signaling the backend to reach the node over plain http instead. Returns 503
// when TLS is configured but the cert is not yet on disk (a cold-start race) so
// the backend retries rather than mis-downgrading to http.
func (s *Server) handleGatewayCert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.gatewayCertPath == "" {
		// No TLS cert configured: the gateway runs --gateway-no-tls. Tell the
		// backend to use plain http.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	pem, err := os.ReadFile(s.gatewayCertPath)
	if err != nil {
		// TLS IS configured (path is set) but the cert is not on disk yet -- a
		// brief cold-start race before the gateway writes it. Do NOT return 204
		// here: 204 means "TLS off, use plain http", and downgrading to http
		// against a TLS gateway would fail. Return 503 so the backend RETRIES
		// (from cert_refresh_url) once the cert exists, instead of mis-detecting
		// the node as no-TLS.
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.WriteHeader(http.StatusOK)
	w.Write(pem)
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || token == r.Header.Get("Authorization") {
			http.Error(w, `{"error":"authorization required"}`, http.StatusUnauthorized)
			return
		}
		if _, err := s.tokenValidator.ValidateToken(token, s.orgID); err != nil {
			http.Error(w, `{"error":"invalid token"}`, http.StatusUnauthorized)
			return
		}
		// Per-node passcode gate (aceteam#6524): the desktop endpoints expose the
		// operator's screen/input directly over the mesh, so a valid org token is
		// not sufficient — the caller must also present the node passcode via the
		// X-Citadel-Passcode header (or ?passcode= for parity with the WS paths).
		// Fails closed. Skipped only when no verifier is wired.
		if s.passcodeVerifier != nil {
			passcode := r.Header.Get("X-Citadel-Passcode")
			if passcode == "" {
				passcode = r.URL.Query().Get("passcode")
			}
			if !s.passcodeVerifier(passcode) {
				http.Error(w, `{"error":"node passcode required"}`, http.StatusUnauthorized)
				return
			}
		}
		if s.desktopAllowed == nil || !s.desktopAllowed() {
			http.Error(w, `{"error":"desktop permission required"}`, http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// handleScreenshot captures and returns a PNG screenshot of the display.
// GET /api/screenshot
func (s *Server) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Per-request readiness check: verify the desktop environment is usable
	// before attempting capture. Returns 503 with actionable diagnostics when
	// the display or screenshot tools are unavailable.
	if err := desktop.DiagnoseDesktopReadiness(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if re, ok := err.(*desktop.VNCReadinessError); ok {
			json.NewEncoder(w).Encode(map[string]string{
				"error":  re.Error(),
				"reason": re.Reason,
				"detail": re.Detail,
			})
		} else {
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		}
		return
	}

	png, err := desktop.CaptureScreenshot(r.Context())
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Write(png)
}

// handleActions executes mouse/keyboard actions on the display.
// POST /api/actions
func (s *Server) handleActions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Per-request readiness check: verify the desktop environment is usable
	// before attempting input actions.
	if err := desktop.DiagnoseDesktopReadiness(); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if re, ok := err.(*desktop.VNCReadinessError); ok {
			json.NewEncoder(w).Encode(map[string]string{
				"error":  re.Error(),
				"reason": re.Reason,
				"detail": re.Detail,
			})
		} else {
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		}
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "failed to read body"})
		return
	}
	actions, err := desktop.ParseActions(body)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if err := desktop.ExecuteActions(r.Context(), actions); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"ok":      true,
		"actions": len(actions),
	})
}
