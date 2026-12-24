// Package gateway provides an HTTPS reverse proxy that consolidates all Citadel
// node services behind a single TLS endpoint. It routes requests to the
// appropriate backend based on URL path prefix.
//
// Route table:
//
//	/health           -> status server /health
//	/status           -> status server /status
//	/ping             -> status server /ping
//	/services         -> status server /services
//	/api/screenshot   -> status server /api/screenshot
//	/api/actions      -> status server /api/actions
//	/api/...          -> fabric server /api/...
//	/vnc              -> VNC WebSocket proxy (requires websockify)
//	/terminal         -> terminal WebSocket server
package gateway

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
	"github.com/aceteam-ai/citadel-cli/internal/terminal"
)

// ModuleRoutePrefix is the namespace under which EVERY provisioned module is
// exposed on the mesh: the gateway serves a module declaring gateway.prefix=<p>
// at /modules/<p>/ and strips the /modules/<p> prefix before forwarding to the
// module's loopback port, so the module's own paths (/health, /qr.txt, ...) map
// through unchanged. Namespacing under /modules/ prevents collision with builtin
// routes (/terminal, /vnc, /provision, ...) and between modules. Which prefixes
// exist, at which port, and under which capability is DATA in the
// provisioned-service registry -- not code here.
const ModuleRoutePrefix = "/modules/"

// ModuleRoutePath returns the gateway route path for a module prefix:
// "/modules/<prefix>". Used by both the gateway (route registration) and the
// out-of-process URL builder so the convention lives in one place.
func ModuleRoutePath(prefix string) string {
	return ModuleRoutePrefix + prefix
}

// CapabilityResolver reports which capability gates the module served under the
// given gateway prefix (the <p> in /modules/<p>/...), and whether such a module
// is registered. The gateway holds one (backed by the provisioned-service
// registry) so categoryForPath can gate module routes from declared data instead
// of a hardcoded switch. A nil resolver (or unknown prefix) falls back to the
// provision capability, so a module route is never accidentally left ungated.
type CapabilityResolver interface {
	CapabilityForPrefix(prefix string) (capability string, found bool)
}

// Config holds configuration for the gateway server.
type Config struct {
	// Port is the HTTPS port to listen on (default: 8443).
	Port int

	// ListenAddress overrides the listen address.
	// If empty, listens on loopback only (127.0.0.1); the mesh listener is added
	// separately via AddListener. A non-loopback host is an explicit operator
	// opt-in to a LAN bind and is logged loudly by Start.
	ListenAddress string

	// TLSConfig is the TLS configuration with certificates.
	TLSConfig *tls.Config

	// NodeName is used for logging and response headers.
	NodeName string

	// Upstreams maps path prefixes to backend addresses.
	// Populated via AddUpstream before Start.
	Upstreams map[string]*Upstream
}

// Upstream describes a backend service to proxy to.
type Upstream struct {
	// Address is the backend address (e.g., "127.0.0.1:8080").
	//
	// For most upstreams the address is fixed at registration time. For a
	// dynamically-provisioned module (which binds an auto-selected free host port
	// AFTER the gateway has already started), the
	// address is not known when the route is registered. Such a route is
	// registered up front with an empty Address and its target is set later via
	// Server.SetUpstreamAddress; reads go through addr() so a live proxy always
	// forwards to the current target. Direct field reads are avoided in the proxy
	// hot path for exactly that reason.
	Address string

	// StripPrefix removes the matched prefix before forwarding.
	// For example, if the gateway matches "/vnc" and StripPrefix is true,
	// a request to "/vnc/foo" is forwarded as "/foo".
	StripPrefix bool

	// WebSocket indicates this upstream handles WebSocket connections.
	WebSocket bool

	// RewriteHost makes the proxy send the upstream's own host:port as the
	// Host header instead of the caller's. Set it for a local engine that
	// rejects a non-loopback Host (Ollama does). Leave it unset for exposed
	// services, which may build absolute URLs from the Host they were reached by.
	RewriteHost bool

	// IngressPath, when non-empty, is sent to the upstream as the X-Ingress-Path
	// request header: the external prefix this app is served under.
	//
	// This is the Home Assistant "ingress" convention, and it is what makes a
	// subpath-mounted web app work behind StripPrefix. Frigate (and every other
	// HA-ingress-aware app) emits ABSOLUTE asset paths by default --
	// `src="/assets/main.js"` -- which a browser resolves at the gateway ROOT,
	// missing the /expose/<name> prefix entirely, so every asset 404s. Given the
	// header, such an app rewrites its own emitted paths to
	// `src="/expose/<name>/assets/main.js"` and the page loads.
	//
	// Verified against frigate:stable, whose nginx sub_filter rewrites on
	// $http_x_ingress_path:
	//
	//	without header: src="/assets/main-CosNs8ey.js"
	//	with header:    src="/expose/frigate/assets/main-CosNs8ey.js"
	IngressPath string

	// mu guards dynAddr for upstreams whose target is set after registration.
	mu sync.RWMutex
	// dynAddr, when non-empty, overrides Address. It is set via
	// Server.SetUpstreamAddress for dynamically-provisioned upstreams.
	dynAddr string
}

// addr returns the current backend address, preferring a dynamically-set
// address over the static one. Safe for concurrent use.
func (u *Upstream) addr() string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.dynAddr != "" {
		return u.dynAddr
	}
	return u.Address
}

// setAddr updates the dynamic backend address. Safe for concurrent use.
func (u *Upstream) setAddr(a string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.dynAddr = a
}

// Server is the HTTPS reverse proxy gateway.
type Server struct {
	config     Config
	mux        *http.ServeMux
	httpServer *http.Server
	mu         sync.RWMutex

	// permissions controls which capabilities are exposed. When nil, all
	// routes are allowed (backwards-compatible with existing callers).
	permissions      *config.Permissions
	permissionSource config.PermissionSource

	// metering optionally wraps the handler chain with ACET token metering.
	// When non-nil, OpenAI-compatible API requests (/v1/chat/completions,
	// /v1/completions, /v1/embeddings) are metered and billed. Set via
	// SetMetering before Start.
	metering *MeteringMiddleware

	// extraListeners are additional net.Listeners the server will also serve on
	// (e.g., a TLS-wrapped tsnet VPN listener). Added via AddListener before Start.
	extraListeners []net.Listener

	// provisionedResolver maps a /modules/<prefix>/ request to the capability the
	// owning module declared (via the provisioned-service registry). When nil, a
	// module route falls back to the provision capability. Set via
	// SetProvisionedRegistry.
	provisionedResolver CapabilityResolver

	// chatLister, when non-nil, enables the model->engine chat-routing handlers
	// (/v1/chat/completions, /v1/completions, /v1/models). It reports the local
	// serving engines and their models so an incoming chat request is routed to
	// whichever engine serves the requested model. Set via SetChatRouter; see
	// chat_route.go (issue #581, node-side complement of aceteam #6236).
	chatLister ChatModelLister

	// installedLister, when non-nil, reports installed-but-STOPPED serving
	// engines and the model each would serve once swapped in (citadel-cli#686).
	// Consulted only on a chatLister miss, and only alongside a non-nil
	// modelSwapper (no swapper means nothing could act on a match anyway). Set
	// via SetInstalledModelLister; see chat_route.go's resolveWithFallback.
	installedLister ChatModelLister

	// requestRecorder, when non-nil, is called with the resolved engine name
	// every time handleChatCompletions dispatches a request to a local engine.
	// It is the node-routed complement to engine-scraped idle detection
	// (citadel #691): ollama/bonsai/llamacpp expose no request metric an idle
	// tracker can scrape, so this records the request directly at the one place
	// this package proxies to them. Deliberately a plain func, not
	// status.RecordEngineRequest directly, so this package stays free of the
	// heavy internal/status transitive deps (see the ChatUpstream doc comment)
	// and so tests can inject a spy. Set via SetRequestRecorder.
	requestRecorder func(engine string)

	// modelSwapper, when non-nil, is the node's model-hotswap manager
	// (citadel-cli#686), reachable from the chat-route path so an
	// installed-but-not-resident model swaps in before routing to it. Set via
	// SetModelSwapper; see chat_route.go for the construction-order problem
	// this field's wiring originally fixed and resolveWithFallback for how it
	// is actually used in the routing decision.
	modelSwapper ModelSwapper

	// computeLoad counts in-flight calls on the compute routes by request class,
	// so batch-class calls are shed while other work runs (batch_shed.go).
	computeLoad computeLoad
	// batchBusy, when set, reports load the gateway does not route itself; batch
	// calls are shed while it is true. Set via SetBatchBusyProbe.
	batchBusy func() bool

	// started is set once Start has registered the proxy handlers for the routes
	// present at that moment. It gates WireModuleRoute: a route added AFTER Start
	// must have its proxy handler registered live (Start's registration loop has
	// already run), whereas a route added before Start is picked up by that loop.
	started bool

	// exposures maps an exposed-service name (the <name> in /expose/<name>/) to
	// its visibility policy. It is the SOLE gate for /expose/ routes
	// (exposureMiddleware); an unregistered name fails closed (404). See
	// exposure.go (issue #598). Set via SetExposure/Expose/RemoveExposure.
	exposures map[string]*ExposePolicy

	// exposeSigningKey is the per-node secret that signs/verifies `link` access
	// tokens. Empty means no link token can verify (fail closed). Set via
	// SetExposeSigningKey.
	exposeSigningKey []byte

	// meshResolver verifies a caller's mesh identity (tailnet login + same-owner)
	// for private/org exposures. Nil makes private/org fail closed. Set via
	// SetMeshResolver; the cmd layer wires network.WhoIsPeer.
	meshResolver MeshIdentityResolver

	// dirExposures maps an exposure's route prefix ("/expose/<name>") to the
	// confined directory root backing it, for the directory-source expose type
	// (issue #943). Kept as its OWN map (not folded into config.Upstreams)
	// because a directory share is served directly by this package, never
	// reverse-proxied — see expose_dir.go. Set via ExposeDir; a name's source
	// type, once registered here or in config.Upstreams, is fixed for the life
	// of the process (see ExposeDir/Expose's cross-type guard) because
	// http.ServeMux has no deregister, so the mux pattern for a prefix can only
	// ever be claimed by one dispatcher.
	dirExposures map[string]*dirRoot

	// cacheProvider, when non-nil, enables the authenticated read-only model-cache
	// serving routes (/cache/...) — the server side of citadel-cli#1013. It
	// returns a read-only snapshot of the node's cache index plus the resolved
	// on-disk cache root, called per request so serving reflects live index
	// state. Set via SetCacheServer; see cache_serve.go for the gate (mesh
	// same-owner identity + Files capability + node passcode) and the per-family
	// read surface. Registered from Start alongside the chat routes.
	cacheProvider CacheIndexProvider

	// borrowCfg, when non-nil, enables the peer-service borrowing routes
	// (/borrow/...) — the SERVING side of citadel-cli#1289. It lets a same-owner
	// mesh peer (or the platform infra identity) borrow a loopback service
	// (embedding, transcription, ...) over the mesh, with a signed serving work
	// receipt + work record. Set via SetBorrowServer; see borrow_serve.go for the
	// gate (serviceborrow.Decide over this server's meshResolver) and the
	// proxy-to-loopback read surface. Registered from Start alongside the cache
	// routes.
	borrowCfg *BorrowServeConfig

	// v1Allowed is the optional platform-infra allowlist for /v1/* callers
	// (SetV1AllowedLogins). Nil means same-owner mesh peers only.
	v1Allowed     V1AllowedLogins
	meshChatMeter MeshChatMeter
	// meshChatDeadline overrides MeshChatHandlerDeadline (tests only).
	meshChatDeadline         time.Duration
	statusReadTokenValidator terminal.TokenValidator
	statusReadOrgID          string
}

// NewServer creates a new gateway server.
func NewServer(cfg Config) *Server {
	if cfg.Port == 0 {
		cfg.Port = 8443
	}
	if cfg.Upstreams == nil {
		cfg.Upstreams = make(map[string]*Upstream)
	}

	s := &Server{
		config: cfg,
		mux:    http.NewServeMux(),
	}

	return s
}

// AddListener registers an additional net.Listener that the server will also
// serve on when Start is called. For HTTPS gateways, the listener should
// already be TLS-wrapped (e.g., via tls.NewListener). Must be called before Start.
func (s *Server) AddListener(ln net.Listener) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.extraListeners = append(s.extraListeners, ln)
}

// AddUpstream registers a backend for the given path prefix.
// Must be called before Start.
func (s *Server) AddUpstream(pathPrefix string, upstream *Upstream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.config.Upstreams[pathPrefix] = upstream
}

// SetUpstreamAddress updates the backend address of an already-registered
// upstream. It is the mechanism a dynamically-provisioned module uses to point
// a route (registered up front with an empty Address) at its real host port once
// that port is known -- a module binds an auto-selected free host port after the
// gateway has started. Returns an error if no upstream is
// registered for the given prefix. Safe to call after Start (reads go through
// the per-request resolveTarget in registerProxy).
func (s *Server) SetUpstreamAddress(prefix, address string) error {
	s.mu.RLock()
	upstream, ok := s.config.Upstreams[prefix]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("gateway: no upstream registered for prefix %q", prefix)
	}
	upstream.setAddr(address)
	return nil
}

// WireModuleRoute points the /modules/<prefix> route at address for a LIVE
// (post-Start) module exposure. It is the re-wire-safe counterpart to
// AddUpstream+SetUpstreamAddress and exists to close the #449 landmine:
//
//   - If the route already exists, it MUTATES the existing *Upstream's address.
//     It must not replace the map entry: registerProxy (run once at Start) closed
//     over the original *Upstream pointer, so swapping in a new object would
//     orphan the update -- the running proxy would keep reading the old object's
//     address. That is exactly why a re-provision that moved the bridge port left
//     the route dialing the dead port until a full restart re-captured it.
//   - If the route is new and the server has already started, it creates the
//     upstream AND registers its proxy handler live (registerProxy), so a module
//     first exposed after Start is reachable without a restart. Before Start, it
//     just records the route; Start's registration loop wires the handler.
//
// stripPrefix applies only when the route is created; for an existing route the
// registration-time options are kept. Safe for concurrent use.
func (s *Server) WireModuleRoute(prefix, address string, stripPrefix bool) error {
	if prefix == "" {
		return fmt.Errorf("gateway: WireModuleRoute requires a non-empty prefix")
	}
	s.mu.Lock()
	upstream, ok := s.config.Upstreams[prefix]
	if !ok {
		upstream = &Upstream{StripPrefix: stripPrefix}
		// Set the address BEFORE the handler can serve traffic so a brand-new route
		// never has a window where its proxy is live but points nowhere (a spurious
		// 502). registerProxy touches only the concurrency-safe mux and closes over
		// this upstream pointer, so the per-request resolveTarget reads this address.
		upstream.setAddr(address)
		s.config.Upstreams[prefix] = upstream
		// A route that appears after Start must have its handler registered here;
		// before Start, the Start loop registers it.
		if s.started {
			s.registerProxy(prefix, upstream)
		}
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	// Existing route: mutate the object the running proxy handler already captured.
	upstream.setAddr(address)
	return nil
}

// SetPermissions sets the capability permissions for route filtering.
// When nil, all routes are allowed. Must be called before Start.
func (s *Server) SetPermissions(p *config.Permissions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.permissions = p
}

// SetPermissionSource selects the live local policy for routed capabilities.
func (s *Server) SetPermissionSource(source config.PermissionSource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.permissionSource = source
}

// SetProvisionedRegistry wires the resolver the permission layer uses to gate
// /modules/<prefix>/ requests by the capability the owning module declared.
// Passing nil clears it (module routes then fall back to the provision
// capability). Safe to call after Start (the permission check reads it under the
// lock), so the running gateway can adopt a registry that gains entries over
// time. Typically the caller passes a *provisionedservice.Registry.
func (s *Server) SetProvisionedRegistry(r CapabilityResolver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.provisionedResolver = r
}

// SetMetering enables ACET token metering on the gateway. When set,
// OpenAI-compatible API requests are intercepted to extract token usage
// and record billing transactions. Must be called before Start.
func (s *Server) SetMetering(m *MeteringMiddleware) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metering = m
}

// modulePrefixFromPath extracts the module prefix from a /modules/<prefix>/...
// (or exact /modules/<prefix>) request path, or "" if the path is not a module
// route. It is the inverse of ModuleRoutePath.
func modulePrefixFromPath(path string) string {
	if !strings.HasPrefix(path, ModuleRoutePrefix) {
		return ""
	}
	rest := strings.TrimPrefix(path, ModuleRoutePrefix)
	if rest == "" {
		return ""
	}
	// The prefix is the first path segment; anything after the next slash is the
	// module's own path.
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[:i]
	}
	return rest
}

// categoryForRequest returns the permission category gating a request path. For
// builtin routes it uses the stable hardcoded mapping (categoryForPath). For a
// /modules/<prefix>/ route it consults the provisioned-service registry (via
// resolver) for the capability the owning module DECLARED, defaulting to
// "provision" when the resolver is nil or the prefix is unknown -- so a module
// route is never left ungated. This is the registry-driven replacement for the
// old hardcoded per-module switch.
func categoryForRequest(path string, resolver CapabilityResolver) string {
	if prefix := modulePrefixFromPath(path); prefix != "" {
		if resolver != nil {
			if capability, found := resolver.CapabilityForPrefix(prefix); found && capability != "" {
				return capability
			}
		}
		// Unknown/registry-less module route: fall back to provision rather than
		// leaving it open (fail closed).
		return "provision"
	}
	return categoryForPath(path)
}

// categoryForPath returns the permission category for a BUILTIN request path, or
// "" if the path should always be allowed (health, status, ping, root). Module
// routes (/modules/<prefix>/) are handled by categoryForRequest, which layers a
// registry lookup on top of this.
func categoryForPath(path string) string {
	// Exposed-service routes (/expose/<name>/) are gated SOLELY by
	// exposureMiddleware (identity/token visibility), never by the capability
	// switch. Always-allow them here so a `link` recipient — who has no capability
	// and no node passcode — is not rejected by the capability/passcode gate
	// before the visibility middleware runs. exposureMiddleware fails closed for
	// any unregistered /expose/<name>, so this is not an open door. See
	// exposure.go (issue #598).
	if strings.HasPrefix(path, ExposeRoutePrefix) {
		return ""
	}
	// Model-cache serving routes (/cache/...) are gated SOLELY by the cache
	// handler's own authorize check (mesh same-owner identity + Files capability
	// + node passcode), which — unlike this capability layer — fails CLOSED on
	// nil permissions. Always-allow here so permissionMiddleware's allow-all-on-
	// nil path never runs a passcode check BEFORE the handler's identity-first
	// gate (a bcrypt/vault call an unauthenticated caller must never reach). See
	// cache_serve.go (citadel-cli#1013).
	if strings.HasPrefix(path, CacheRoutePrefix) {
		return ""
	}
	// Peer-service borrowing routes (/borrow/...) are gated SOLELY by the borrow
	// handler's own same-owner/platform-infra identity check (which, unlike this
	// capability layer, fails CLOSED), and the signed work record is the meter —
	// so they are deliberately NOT routed through permissionMiddleware or the
	// metering middleware. Always-allow here so the capability/passcode gate never
	// runs before the handler's identity-first gate. See borrow_serve.go
	// (citadel-cli#1289).
	if strings.HasPrefix(path, serviceborrow.RoutePrefix) {
		return ""
	}
	// Terminal/console
	if path == "/terminal" || strings.HasPrefix(path, "/terminal/") {
		return "console"
	}
	// Desktop: VNC, screenshots, actions
	if path == "/vnc" || strings.HasPrefix(path, "/vnc/") {
		return "desktop"
	}
	// H.264 desktop stream (citadel-cli#501): the work-mode deskstream server
	// is loopback-only and reached solely through this route.
	if path == "/desktop" || strings.HasPrefix(path, "/desktop/") {
		return "desktop"
	}
	if path == "/api/screenshot" || strings.HasPrefix(path, "/api/screenshot/") {
		return "desktop"
	}
	if path == "/api/actions" || strings.HasPrefix(path, "/api/actions/") {
		return "desktop"
	}
	// Services
	if path == "/services" || strings.HasPrefix(path, "/services/") {
		return "services"
	}
	// SSH
	if path == "/ssh" || strings.HasPrefix(path, "/ssh/") {
		return "ssh"
	}
	// Provisioning
	if path == "/provision" || strings.HasPrefix(path, "/provision/") {
		return "provision"
	}
	// Everything else (health, status, ping, root, unknown) is always allowed.
	// Provisioned-module routes (/modules/<prefix>/) are gated by
	// categoryForRequest via the registry, not here.
	return ""
}

// passcodeFromRequest extracts the per-node passcode a caller presents for a
// sensitive surface. The header is the primary channel; the query parameter is
// the fallback for WebSocket clients (e.g. the browser terminal/VNC), which
// cannot set custom headers on the upgrade request.
func passcodeFromRequest(r *http.Request) string {
	if h := r.Header.Get("X-Citadel-Passcode"); h != "" {
		return h
	}
	return r.URL.Query().Get("passcode")
}

// permissionMiddleware checks permissions before passing requests to the next handler.
// If permissions are nil, all requests pass through.
func (s *Server) permissionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.RLock()
		perms := s.permissions
		source := s.permissionSource
		resolver := s.provisionedResolver
		s.mu.RUnlock()
		category := categoryForRequest(r.URL.Path, resolver)
		if source != nil && category != "" {
			var err error
			perms, err = source()
			if err != nil || perms == nil {
				http.Error(w, "node policy unavailable", http.StatusForbidden)
				return
			}
		}

		if perms != nil && category != "" {
			blocked := !config.CapabilityEnabled(perms, category)
			if blocked {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":"capability disabled by node operator"}`)
				return
			}

			// Passcode gate (aceteam#6524): an ENABLED sensitive surface
			// (console/desktop/files) additionally requires the per-node passcode,
			// so "enabled" is not "open to anyone on the org mesh". The caller
			// presents it via the X-Citadel-Passcode header (or ?passcode= for
			// WebSocket clients that cannot set headers). Fails CLOSED: a node with
			// no passcode set, or a wrong/absent passcode, is denied — enabling a
			// surface without a passcode never silently opens it.
			if config.IsSensitiveCategory(category) {
				if !perms.VerifyPasscode(passcodeFromRequest(r)) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					fmt.Fprint(w, `{"error":"node passcode required"}`)
					return
				}
			}
		}
		if source != nil && category != "" {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			if !source.StillPermitted(category, perms.PasscodeHash) {
				http.Error(w, "node policy changed", http.StatusForbidden)
				return
			}
			go source.Watch(ctx, category, perms.PasscodeHash, cancel)
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// Start begins listening for HTTPS connections. Blocks until context is cancelled.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()

	// Build the route table
	for prefix, upstream := range s.config.Upstreams {
		s.registerProxy(prefix, upstream)
	}
	// Directory-source exposures (#943): registered separately from the proxy
	// upstreams above since a directory share is served directly, not proxied.
	// Anything added after this point (ExposeDir called live) must register its
	// own handler — see wireExposeDirRoute's s.started gate.
	for prefix, dr := range s.dirExposures {
		s.registerDirHandler(prefix, dr)
	}
	// Model->engine chat routing (#581): unlike the static upstreams above, the
	// chat routes resolve their backend per request from the requested model, so
	// they are registered by a dedicated method rather than the upstream loop.
	// Same mux, so they are reachable on both the LAN and the VPN listener.
	if s.chatLister != nil {
		s.registerChatRoutes()
	}
	// Authenticated read-only model-cache serving (citadel-cli#1013): like the
	// chat routes, these serve per request from live index state and ride the
	// same mux (LAN + VPN listeners), gated by the cache handler's own
	// identity-first authorize check. See cache_serve.go.
	if s.cacheProvider != nil {
		s.registerCacheRoutes()
	}
	// Peer-service borrowing routes (/borrow/...) — the serving side of
	// citadel-cli#1289. Like the cache routes, they ride the same mux (LAN + VPN
	// listeners), gated SOLELY by the borrow handler's own same-owner/infra
	// identity check (borrow_serve.go).
	if s.borrowCfg != nil {
		s.registerBorrowRoutes()
	}
	// Any route added after this point (WireModuleRoute) must register its own
	// proxy handler live, since this loop has already run.
	s.started = true

	// Root handler — returns 404 for unmatched paths or gateway info for "/"
	s.mux.HandleFunc("/", s.handleRoot)

	listenAddr := s.config.ListenAddress
	if listenAddr == "" {
		listenAddr = fmt.Sprintf("127.0.0.1:%d", s.config.Port)
	}
	if !listenAddrIsLoopback(listenAddr) {
		log.Printf("[Gateway] WARNING: listening on %s, which is reachable beyond this host. routes proxied to loopback upstreams (status, services, screenshot and others) are reachable by LAN callers; peer-read routes require identity. Prefer the default loopback+mesh bind.", listenAddr)
	}

	s.httpServer = &http.Server{
		Addr:         listenAddr,
		Handler:      s.BuildHandler(),
		TLSConfig:    s.config.TLSConfig,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 120 * time.Second, // Long for WebSocket/streaming
		IdleTimeout:  120 * time.Second,
	}
	s.mu.Unlock()

	// Start listening
	errCh := make(chan error, 1)
	go func() {
		var err error
		if s.config.TLSConfig != nil {
			// TLS mode — certs are in the TLSConfig, so pass empty cert/key paths
			err = s.httpServer.ListenAndServeTLS("", "")
		} else {
			// Plain HTTP fallback (for testing or when --no-tls is set)
			err = s.httpServer.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	// Serve on any extra listeners (e.g., TLS-wrapped tsnet VPN listener)
	for _, ln := range s.extraListeners {
		ln := ln // capture loop variable
		log.Printf("[Gateway] also listening on %s (VPN)", ln.Addr().String())
		go func() {
			if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Printf("[Gateway] VPN listener error: %v", err)
			}
		}()
	}

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return s.httpServer.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// registerProxy sets up the reverse proxy handler for a given path prefix.
//
// The upstream target is resolved per request (via upstream.addr()) rather than
// captured once, so a dynamically-provisioned upstream whose address is set
// after Start (see SetUpstreamAddress) is honored on the next request without
// re-registering the route. An unset target yields a 502 rather than a panic.
func (s *Server) registerProxy(prefix string, upstream *Upstream) {
	// resolveTarget returns the current upstream URL, or nil when the upstream
	// has no address yet (dynamic upstream not provisioned).
	resolveTarget := func() *url.URL {
		addr := upstream.addr()
		if addr == "" {
			return nil
		}
		target, err := url.Parse("http://" + addr)
		if err != nil {
			log.Printf("[Gateway] invalid upstream address %q for %s: %v", addr, prefix, err)
			return nil
		}
		return target
	}

	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			target := resolveTarget()
			if target == nil {
				// Signal unavailability to the transport so ErrorHandler runs.
				req.URL.Scheme = "http"
				req.URL.Host = "gateway-upstream-unset.invalid"
			} else {
				req.URL.Scheme = target.Scheme
				req.URL.Host = target.Host
				if upstream.RewriteHost {
					req.Host = target.Host
				}
			}
			req.Header.Set("X-Forwarded-For", req.RemoteAddr)
			req.Header.Set("X-Forwarded-Proto", "https")
			// Set for subpath-mounted upstreams, DELETED otherwise: the value is
			// a trusted statement about how the gateway mounted this route, so a
			// client must never be able to supply its own and steer an upstream's
			// generated URLs.
			if upstream.IngressPath != "" {
				req.Header.Set("X-Ingress-Path", upstream.IngressPath)
			} else {
				req.Header.Del("X-Ingress-Path")
			}
			if s.config.NodeName != "" {
				req.Header.Set("X-Citadel-Node", s.config.NodeName)
			}

			if upstream.StripPrefix && prefix != "/" {
				req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
				if req.URL.Path == "" {
					req.URL.Path = "/"
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("[Gateway] proxy error for %s -> %s: %v", r.URL.Path, upstream.addr(), err)
			http.Error(w, fmt.Sprintf(`{"error":"upstream unavailable","upstream":"%s"}`, prefix), http.StatusBadGateway)
		},
	}

	// For WebSocket upstreams, we need to handle the Upgrade header
	if upstream.WebSocket {
		wsProxy := func(w http.ResponseWriter, r *http.Request) {
			target := resolveTarget()
			if target == nil {
				http.Error(w, fmt.Sprintf(`{"error":"upstream unavailable","upstream":"%s"}`, prefix), http.StatusBadGateway)
				return
			}
			s.proxyWebSocket(w, r, target, prefix, upstream.StripPrefix)
		}
		s.mux.HandleFunc(prefix+"/", func(w http.ResponseWriter, r *http.Request) {
			if isWebSocketUpgrade(r) {
				wsProxy(w, r)
				return
			}
			proxy.ServeHTTP(w, r)
		})
		// Also handle the exact prefix (no trailing slash)
		s.mux.HandleFunc(prefix, func(w http.ResponseWriter, r *http.Request) {
			if isWebSocketUpgrade(r) {
				wsProxy(w, r)
				return
			}
			proxy.ServeHTTP(w, r)
		})
	} else {
		// Register with trailing slash for subtree matching
		s.mux.HandleFunc(prefix+"/", func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		})
		// Exact match
		s.mux.HandleFunc(prefix, func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		})
	}
}

// handleRoot returns gateway info for "/" or 404 for unmatched paths.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	s.mu.RLock()
	routes := make([]string, 0, len(s.config.Upstreams))
	for prefix := range s.config.Upstreams {
		routes = append(routes, prefix)
	}
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"gateway":"citadel","node":"%s","routes":%d}`, s.config.NodeName, len(routes))
}

// proxyWebSocket handles WebSocket upgrade requests by dialing the upstream
// and doing bidirectional byte copy.
func (s *Server) proxyWebSocket(w http.ResponseWriter, r *http.Request, target *url.URL, prefix string, stripPrefix bool) {
	// Hijack the connection
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket hijack not supported", http.StatusInternalServerError)
		return
	}

	clientConn, _, err := hijacker.Hijack()
	if err != nil {
		http.Error(w, fmt.Sprintf("hijack error: %v", err), http.StatusInternalServerError)
		return
	}
	defer clientConn.Close()

	// Dial the upstream
	dialer := net.Dialer{Timeout: 10 * time.Second}
	upstreamConn, err := dialer.DialContext(r.Context(), "tcp", target.Host)
	if err != nil {
		clientConn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
		return
	}
	defer upstreamConn.Close()
	stopClose := context.AfterFunc(r.Context(), func() {
		clientConn.Close()
		upstreamConn.Close()
	})
	defer stopClose()

	// Reconstruct the request to send to upstream
	path := r.URL.Path
	if stripPrefix && prefix != "/" {
		path = strings.TrimPrefix(path, prefix)
		if path == "" {
			path = "/"
		}
	}
	requestURI := path
	if r.URL.RawQuery != "" {
		requestURI = path + "?" + r.URL.RawQuery
	}
	reqLine := fmt.Sprintf("%s %s HTTP/1.1\r\n", r.Method, requestURI)
	clientConn.SetDeadline(time.Time{})

	// Forward the original request headers
	upstreamConn.Write([]byte(reqLine))
	r.Header.Set("Host", target.Host)
	// Overwrite, never trust, a client-supplied value: the upstream treats
	// X-Forwarded-For as a statement by this gateway (same as the HTTP
	// ReverseProxy Director above).
	r.Header.Set("X-Forwarded-For", r.RemoteAddr)
	r.Header.Write(upstreamConn)
	upstreamConn.Write([]byte("\r\n"))

	// Bidirectional copy
	done := make(chan struct{}, 2)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := upstreamConn.Read(buf)
			if n > 0 {
				clientConn.Write(buf[:n])
			}
			if err != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := clientConn.Read(buf)
			if n > 0 {
				upstreamConn.Write(buf[:n])
			}
			if err != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-r.Context().Done():
	}
}

// isWebSocketUpgrade checks if the request is a WebSocket upgrade.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Connection"), "upgrade") &&
		strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// BuildHandler constructs the full middleware chain (logging + permissions +
// optional metering + mux) without starting a server. Useful for testing the
// middleware stack.
func (s *Server) BuildHandler() http.Handler {
	var handler http.Handler = s.mux
	// exposureMiddleware wraps CLOSEST to the mux so it is the last gate before a
	// request reaches the proxy. It gates ONLY /expose/<name>/ routes (identity/
	// token visibility) and passes everything else through untouched. It sits
	// inside the capability layer on purpose: categoryForPath always-allows
	// /expose/, so the capability gate never rejects a link/org caller before this
	// runs — this middleware is the sole authority for exposed routes.
	handler = s.exposureMiddleware(handler)
	if s.metering != nil {
		handler = s.metering.WrapHandler(handler)
	}
	// peerReadMiddleware is outermost after logging so a caller without
	// peer identity or a status-read token is refused before any capability, passcode or metering work.
	return s.loggingMiddleware(s.peerReadMiddleware(s.permissionMiddleware(handler)))
}

// listenAddrIsLoopback reports whether a host:port listen address binds
// loopback only. An empty host or an unspecified address (0.0.0.0, ::) is not.
func listenAddrIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// loggingMiddleware logs all requests.
func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("[Gateway] %s %s from %s (%s)",
			r.Method, r.URL.Path, r.RemoteAddr, time.Since(start).Round(time.Millisecond))
	})
}
