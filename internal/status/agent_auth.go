package status

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
)

// PeerVerifier reports whether the mesh peer behind remoteAddr ("ip:port") is a
// verified device that may call the read-only /agent/* routes. The production
// implementation (cmd.meshPeerVerifier) resolves the address through the
// coordination server's WhoIs and requires a same-owner peer with a stable
// device and owner id. Any error must be reported as false.
type PeerVerifier func(ctx context.Context, remoteAddr string) bool

// hasForwardingHeader reports whether the request carries a proxy header.
// Presence, not value: an empty or duplicated header still marks a forwarded
// request.
func hasForwardingHeader(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP"} {
		if len(r.Header.Values(h)) > 0 {
			return true
		}
	}
	return false
}

// selfMeshSource reports whether the request's source address is one of this
// node's own mesh addresses: a self-dial (e.g. a raw headerless local path
// that dials the node's own mesh IP, citadel-cli#2235). WhoIs resolves the
// node's own address to the node's own same-owner identity, so the peer
// verifier vouches for it; a self source is never an external peer and must be
// refused by the peer gate. selfIPs is a single snapshot of the node's
// SelfMeshIPs callback, taken once per request.
func selfMeshSource(r *http.Request, selfIPs []netip.Addr) bool {
	src, ok := addrIP(r.RemoteAddr)
	if !ok || !src.IsValid() {
		return false
	}
	for _, self := range selfIPs {
		if self.Unmap() == src {
			return true
		}
	}
	return false
}

// requireAgentCaller gates the read-only /agent/* routes on the plaintext
// listener. Neither mesh origin nor loopback is an identity: it admits only a
// mesh peer the PeerVerifier vouches for or a valid org token, and refuses
// everyone else (a CGNAT source with no verified identity, any loopback
// source, and a self-dial whose own mesh identity WhoIs would vouch for).
func (s *Server) requireAgentCaller(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !hasForwardingHeader(r) && isVPNOrigin(r) && s.selfMeshIPs != nil && s.peerVerifier != nil {
			// One snapshot of the self mesh addresses per request, shared by the
			// destination check and the self-dial check.
			selfIPs := s.selfMeshIPs()
			if !selfMeshSource(r, selfIPs) && meshDestination(r, selfIPs) && s.peerVerifier(r.Context(), r.RemoteAddr) {
				next(w, r)
				return
			}
		}
		if s.tokenValidator != nil {
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if token != "" && token != r.Header.Get("Authorization") {
				if _, err := s.tokenValidator.ValidateToken(token, s.orgID); err == nil {
					next(w, r)
					return
				}
			}
		}
		writeJSONError(w, "a verified caller is required: same-owner mesh identity or a valid token", http.StatusForbidden)
	}
}

// agentMovedToControl is the fail-closed stub left on the plaintext listener
// for /agent/* routes that read node content or mutate state. Every caller,
// loopback and mesh peers included, is pointed at the mTLS control listener;
// next is never run.
func (s *Server) agentMovedToControl(_ http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		msg := "this endpoint requires a coordinator mTLS client certificate on the control listener"
		if s.controlEnabled() {
			msg = fmt.Sprintf("%s (port %d)", msg, s.controlPort)
		}
		writeJSONError(w, msg, http.StatusForbidden)
	}
}

// requireStatusRead keeps loopback CLI reads available. Other connections need
// a verified peer arriving on a mesh destination or a token for this
// organization. Forwarding headers never grant peer identity on the direct
// mesh listener. The gateway's proxy hop
// forwards status reads over loopback with X-Forwarded-For after its own gate,
// so this listener must continue to admit loopback with that header.
func (s *Server) requireStatusRead(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ip, ok := addrIP(r.RemoteAddr); ok && ip.IsLoopback() {
			next(w, r)
			return
		}
		if !hasForwardingHeader(r) && isVPNOrigin(r) && s.selfMeshIPs != nil &&
			meshDestination(r, s.selfMeshIPs()) && s.readPeerVerifier != nil && s.readPeerVerifier(r.Context(), r.RemoteAddr) {
			next(w, r)
			return
		}
		if s.tokenValidator != nil && s.orgID != "" {
			const prefix = "Bearer "
			if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, prefix) && len(auth) > len(prefix) {
				if info, err := s.tokenValidator.ValidateToken(strings.TrimPrefix(auth, prefix), s.orgID); err == nil && info != nil && info.OrgID == s.orgID {
					next(w, r)
					return
				}
			}
		}
		writeJSONError(w, "verified peer identity or valid org token required", http.StatusForbidden)
	}
}
