package ingress

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// Server assembles the public listener's handler: it routes the reserved health
// host to the health check and everything else to the reverse proxy, and serves
// HTTPS with the CertProvider's TLS config.
type Server struct {
	appsDomain  string
	healthHost  string
	proxy       http.Handler
	cert        CertProvider
	isConnected func() bool // mesh connectivity (network.IsGlobalConnected in prod)
	routesReady func() bool // routes fetched at least once (Client.FetchedOnce)
	logf        func(format string, args ...any)

	shutdownGrace time.Duration // drain window for graceful shutdown
}

// ServerConfig configures a Server.
type ServerConfig struct {
	AppsDomain  string
	Proxy       http.Handler
	Cert        CertProvider
	IsConnected func() bool
	RoutesReady func() bool
	Logf        func(format string, args ...any)
	// ShutdownGrace bounds how long graceful shutdown waits for in-flight
	// requests to drain before the remaining connections are force-closed.
	// Optional; defaults to defaultShutdownGrace when <= 0.
	ShutdownGrace time.Duration
}

// NewServer builds a Server.
func NewServer(cfg ServerConfig) *Server {
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Server{
		appsDomain: cfg.AppsDomain,
		// The health endpoint lives on the PUBLIC listener under a reserved host
		// (per the DoR health-check correction), NOT a loopback /healthz: the
		// redundancy nameserver probes each ingress over the public path and uses
		// the wildcard-cert TLS handshake as origin authenticity. `_health` can
		// never collide with a slug -- the underscore fails slugRegexp.
		healthHost:  "_health." + cfg.AppsDomain,
		proxy:       cfg.Proxy,
		cert:        cfg.Cert,
		isConnected: cfg.IsConnected,
		routesReady: cfg.RoutesReady,
		logf:        logf,

		shutdownGrace: shutdownGraceOr(cfg.ShutdownGrace),
	}
}

// shutdownGraceOr returns grace when set, otherwise the default drain window.
func shutdownGraceOr(grace time.Duration) time.Duration {
	if grace <= 0 {
		return defaultShutdownGrace
	}
	return grace
}

// Handler is the top-level HTTP handler for the public listener.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hostWithoutPort(r.Host) == s.healthHost {
			s.handleHealth(w)
			return
		}
		s.proxy.ServeHTTP(w, r)
	})
}

// handleHealth returns 200 only when the mesh is connected AND routes have been
// fetched at least once. The wildcard cert being loaded is proven implicitly:
// startup blocks on CertProvider.Start before the listener serves, so a
// completed TLS handshake IS the "cert loaded" signal. The body carries nothing
// beyond the status word -- no route count, no mesh IP.
func (s *Server) handleHealth(w http.ResponseWriter) {
	ready := s.isConnected != nil && s.isConnected() &&
		s.routesReady != nil && s.routesReady()
	if !ready {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("not ready\n"))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

// Serve serves HTTPS on ln until ctx is cancelled, then shuts down gracefully.
// The caller supplies the listener (in production a plain host net.Listen on
// :443; in tests a 127.0.0.1:0 listener) so this never binds a public port on
// its own. CertProvider.Start must have already succeeded.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	// baseCtx is the BaseContext for every in-flight request. Cancelling it
	// (on forced shutdown or when Serve returns) cancels all request contexts,
	// tearing down any upstream proxy connections promptly.
	baseCtx, baseCancel := context.WithCancel(context.Background())
	defer baseCancel()
	srv := &http.Server{
		Handler:   s.Handler(),
		TLSConfig: s.cert.TLSConfig(),
		// ReadHeaderTimeout bounds slow-loris on the header; IdleTimeout reaps
		// idle keep-alives. WriteTimeout is deliberately 0: a non-zero
		// WriteTimeout silently kills SSE streams and long-lived WebSockets.
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
	}
	errCh := make(chan error, 1)
	go func() {
		// Empty cert/key filenames are valid because TLSConfig.GetCertificate is
		// set (by the CertProvider).
		errCh <- srv.ServeTLS(ln, "", "")
	}()

	select {
	case <-ctx.Done():
		s.gracefulStop(srv, baseCancel)
		<-errCh // ServeTLS returns ErrServerClosed once the server is stopped
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// defaultShutdownGrace bounds how long graceful shutdown waits for in-flight
// requests to drain before the remaining connections are force-closed. The
// production default is a generous 10s drain window; tests may pass a much
// shorter ShutdownGrace in ServerConfig.
const defaultShutdownGrace = 10 * time.Second

func (s *Server) gracefulStop(srv *http.Server, baseCancel context.CancelFunc) {
	grace := s.shutdownGrace
	if grace <= 0 {
		grace = defaultShutdownGrace
	}
	// Shutdown closes the listener and idle connections immediately and waits
	// for active connections up to the grace period. Lingering active
	// connections (in-flight proxied streams, SSE) would otherwise hold it open
	// indefinitely, so a timeout here is the force-close trigger.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), grace)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		s.logf("[ingress] graceful shutdown did not drain within %s; forcing close of in-flight connections", grace)
		baseCancel() // cancels all request contexts, tearing down upstream conns
		_ = srv.Close()
	}
}

// RedirectToHTTPS is an optional :80 handler that 308-redirects to the https URL
// of the same host+path. It is a pure handler so it is testable without binding
// :80; the cmd layer wires it only when --http-listen is set.
func RedirectToHTTPS(w http.ResponseWriter, r *http.Request) {
	host := hostWithoutPort(r.Host)
	target := "https://" + host + r.URL.RequestURI()
	http.Redirect(w, r, target, http.StatusPermanentRedirect)
}
