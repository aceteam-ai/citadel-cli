package cobrowsestream

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// badAddr is a net.Addr whose String is not host:port.
type badAddr struct{}

func (badAddr) Network() string { return "tcp" }
func (badAddr) String() string  { return "not-a-host-port" }

// strAddr is a net.Addr with an arbitrary String.
type strAddr string

func (a strAddr) Network() string { return "tcp" }
func (a strAddr) String() string  { return string(a) }

// guardRequest builds a request for localhostRequestAllowed with the given
// local address (via LocalAddrContextKey, as net/http sets it) and remote
// address. A nil la omits the context key entirely.
func guardRequest(t *testing.T, la net.Addr, remoteAddr, host string, origin string) *http.Request {
	t.Helper()
	var r *http.Request
	if remoteAddr == "" {
		r = httptest.NewRequest(http.MethodGet, StreamPath, nil)
	} else {
		r = httptest.NewRequest(http.MethodGet, StreamPath, nil)
		r.RemoteAddr = remoteAddr
	}
	r.Host = host
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if la != nil {
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, la))
	}
	return r
}

// TestLocalhostRequestAllowedTable pins the guard's decision table, including
// the #1872 fixes: a mesh listener dialed by the node itself is treated like a
// loopback listener (a browser on the node must not reach the stream), and a
// missing or unparseable local address fails closed instead of open.
func TestLocalhostRequestAllowedTable(t *testing.T) {
	lo := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5911}
	lo6 := &net.TCPAddr{IP: net.ParseIP("::1"), Port: 5911}
	mesh := &net.TCPAddr{IP: net.ParseIP("100.64.0.5"), Port: 5911}

	tests := []struct {
		name   string
		la     net.Addr
		remote string
		host   string
		origin string
		want   bool
	}{
		// Loopback listener: unchanged behavior from #1870.
		{"loopback no origin loopback host", lo, "127.0.0.1:40000", "127.0.0.1:5911", "", true},
		{"loopback no origin localhost host", lo, "127.0.0.1:40000", "localhost:5911", "", true},
		{"loopback uppercase host", lo, "127.0.0.1:40000", "LOCALHOST:5911", "", true},
		{"loopback trailing-dot host", lo, "127.0.0.1:40000", "localhost.:5911", "", false},
		{"loopback empty host", lo, "127.0.0.1:40000", "", "", false},
		{"loopback foreign host", lo, "127.0.0.1:40000", "evil.example:5911", "", false},
		{"loopback origin", lo, "127.0.0.1:40000", "localhost:5911", "https://example.com", false},
		{"loopback ipv6", lo6, "[::1]:40000", "localhost:5911", "", true},

		// A remote mesh relay sends no Origin, while browser WebSockets do.
		{"mesh remote peer browser origin", mesh, "100.64.0.9:40000", "100.64.0.5:5911", "https://example.com", false},
		{"mesh remote peer no host", mesh, "100.64.0.9:40000", "", "", true},
		{"session bridge browser origin", mesh, "10.88.0.2:40000", "100.64.0.5:5911", "https://example.com", false},
		{"session bridge no origin", mesh, "10.88.0.2:40000", "100.64.0.5:5911", "", true},
		{"mesh unparseable remote", mesh, "not-an-address", "100.64.0.5:5911", "", true},

		// #1872 P1: mesh listener dialed by the node itself (remote IP == local
		// IP) is treated like a loopback listener, so a browser on the node
		// cannot reach the stream even though the local address is not loopback.
		{"mesh self-dial no origin mesh host", mesh, "100.64.0.5:40000", "100.64.0.5:5911", "", false},
		{"mesh self-dial origin", mesh, "100.64.0.5:40000", "100.64.0.5:5911", "https://example.com", false},
		{"mesh self-dial loopback host", mesh, "100.64.0.5:40000", "localhost:5911", "", true},

		// #1872 P2s: a missing or unparseable local address fails closed
		// (the guard applies) instead of open.
		{"no local addr context", nil, "127.0.0.1:40000", "127.0.0.1:5911", "", false},
		{"unparseable local addr", badAddr{}, "127.0.0.1:40000", "127.0.0.1:5911", "", false},
		// The guard still applies (no fail-open), and a loopback Host with no
		// Origin passes it because the port is verifiable; anything else fails.
		{"non-IP host in local addr, loopback host", strAddr("notanip:5911"), "127.0.0.1:40000", "127.0.0.1:5911", "", true},
		{"non-IP host in local addr, foreign host", strAddr("notanip:5911"), "127.0.0.1:40000", "evil.example:5911", "", false},
		{"non-IP host in local addr, origin", strAddr("notanip:5911"), "127.0.0.1:40000", "127.0.0.1:5911", "https://example.com", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := guardRequest(t, tc.la, tc.remote, tc.host, tc.origin)
			if got := localhostRequestAllowed(r); got != tc.want {
				t.Fatalf("localhostRequestAllowed() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestMeshSelfDialRefusedEndToEnd drives a real guarded handler and a request
// that arrived on the mesh listener from the node itself (remote IP == local
// IP): it must get 403 even with a mesh Host and no Origin.
func TestMeshSelfDialRefusedEndToEnd(t *testing.T) {
	f := newFakeChrome()
	defer f.close()
	withFakeCDP(t, f)
	srv := NewServer(Config{}, &fakeSession{port: 9222})
	srv.SetSilent()

	mesh := &net.TCPAddr{IP: net.ParseIP("100.64.0.5"), Port: 5911}
	mux := http.NewServeMux()
	guarded := srv.guardLocalhost(srv.handleStream)
	mux.HandleFunc(StreamPath, func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(mesh))
		guarded(w, r.WithContext(ctx))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	// Self-dial: rewrite the remote address to the node's own mesh address so
	// the guard sees remote IP == local IP.
	r := httptest.NewRequest(http.MethodGet, StreamPath+"?id=cb-x", nil)
	r.Host = "100.64.0.5:5911"
	r.RemoteAddr = "100.64.0.5:40000"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("self-dial on mesh listener: want 403, got %d", rec.Code)
	}

	// Remote peer on the mesh is still served (upgrade proceeds; the fake
	// session is not attachable so the server closes the socket right after).
	r2 := httptest.NewRequest(http.MethodGet, StreamPath+"?id=cb-x", nil)
	r2.Host = "100.64.0.5:5911"
	r2.RemoteAddr = "100.64.0.9:40000"
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, r2)
	if rec2.Code == http.StatusForbidden {
		t.Fatal("remote mesh peer refused, want upgrade")
	}
}
