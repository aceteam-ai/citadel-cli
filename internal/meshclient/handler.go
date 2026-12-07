// Package meshclient is the CALLER-node half of mesh chat: a local endpoint that
// lets a process on this machine (including a separate, quarantined local user)
// use a model served by another node on the mesh without ever holding mesh
// access, a node credential or a platform key.
//
// The local process speaks OpenAI-compatible HTTP over a unix socket to its own
// node and names the target node. The node resolves the target through mesh
// discovery, verifies the peer (same owner, stable device id, pinned gateway
// certificate: serviceborrow.MeshGateway), and forwards the request over the mesh
// under THE NODE'S identity. The peer's gateway then meters the call against that
// node. The local caller learns nothing it did not send: the node builds a fresh
// outbound request with a fixed path and no caller headers.
//
// Admission is by local user id. The kernel reports the connecting process's uid
// (SO_PEERCRED); it is compared with an explicit allowlist from node config and an
// empty allowlist admits nobody. File modes are not the boundary (a socket another
// user must reach cannot be owner-only); the uid check is. See server_linux.go.
package meshclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

// TargetHeader names the peer a request is for. Its value is a node name or a
// stable node id, never an address, and it is never forwarded.
const TargetHeader = "X-Citadel-Mesh-Target"

const (
	// MaxRequestBytes bounds a forwarded request body (the gateway applies the
	// same bound on its side).
	MaxRequestBytes = 8 << 20
	// connectTimeout bounds peer verification and the gateway certificate
	// bootstrap (a TLS handshake blocks until a deadline).
	connectTimeout = 15 * time.Second
)

// Forwarding to the peer is bounded so a peer that accepts the connection and
// never answers, or a stream that stops, releases the listener's slot. They are
// variables so a test need not wait minutes.
var (
	// peerHeaderTimeout is how long the peer has to start its response. The peer's
	// gateway cuts any response at its own 120s write timeout, so a peer that has
	// said nothing after this is not working on the call.
	peerHeaderTimeout = 150 * time.Second
	// forwardDeadline bounds the whole forward, response copy included. It matches
	// the serving gateway's handler deadline (the outer bound on a metered call).
	forwardDeadline = 10 * time.Minute
)

// allowedPaths are the only paths the node will call on a peer.
var allowedPaths = map[string]bool{
	"/v1/chat/completions": true,
	"/v1/completions":      true,
}

// Resolver turns a target name into a mesh peer. Production wraps mesh.ResolveTarget.
type Resolver func(ctx context.Context, target string) (mesh.Peer, error)

// Handler serves the local OpenAI-compatible endpoint. Gateway connects to a
// verified peer; in production it is serviceborrow.NewMeshGateway, so a
// non-mesh address, an unverified or different-owner peer, and any dial to
// somewhere else are refused before a byte is sent.
type Handler struct {
	Resolve Resolver
	Gateway serviceborrow.MeshGateway
}

// NewHandler builds a Handler. It does not limit concurrency itself: Serve and
// ServeLoopback give each listener its own limit.
func NewHandler(resolve Resolver, gw serviceborrow.MeshGateway) *Handler {
	return &Handler{Resolve: resolve, Gateway: gw}
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":{"type":"`+code+`","message":"`+msg+`"}}`)
}

// validTarget accepts a node name or stable id: bounded, printable, and not an
// address. The rule lives in config so the file and the request agree.
func validTarget(t string) bool { return config.ValidMeshChatTarget(t) }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !allowedPaths[r.URL.Path] {
		writeErr(w, http.StatusNotFound, "not_found", "unknown path")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	target := strings.TrimSpace(r.Header.Get(TargetHeader))
	if !validTarget(target) {
		writeErr(w, http.StatusBadRequest, "invalid_target", "set "+TargetHeader+" to a node name or stable id (not an address)")
		return
	}
	// In-flight limits and the body read deadline belong to each listener (Serve,
	// ServeLoopback wrap this handler), so one lane cannot take another's slots.
	body, err := readBody(w, r)
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large or unreadable")
		return
	}

	peer, err := h.Resolve(r.Context(), target)
	switch {
	case errors.Is(err, mesh.ErrTargetNotFound):
		writeErr(w, http.StatusNotFound, "target_not_found", "no online peer matches that node")
		return
	case errors.Is(err, mesh.ErrTargetAmbiguous):
		writeErr(w, http.StatusConflict, "target_ambiguous", "more than one peer matches; use the stable node id")
		return
	case errors.Is(err, mesh.ErrTargetIsAddress), errors.Is(err, mesh.ErrTargetEmpty):
		writeErr(w, http.StatusBadRequest, "invalid_target", "target must be a node name or stable id")
		return
	case err != nil:
		writeErr(w, http.StatusBadGateway, "discovery_failed", "could not list mesh peers")
		return
	}

	// The peer address came from discovery, never from the caller. Connect
	// verifies it again (mesh address, same owner, stable ids) before any dial.
	cctx, cancel := context.WithTimeout(r.Context(), connectTimeout)
	pc, err := h.Gateway.Connect(cctx, peer.IP)
	cancel()
	if err != nil {
		writeErr(w, http.StatusBadGateway, "peer_unavailable", "could not establish a verified connection to that node's gateway (does it run 'citadel work --gateway'?)")
		return
	}

	// A fresh request: fixed path, body verbatim, and only the two headers that
	// shape the response. No caller header (Authorization, forwarding headers, the
	// target) crosses the mesh.
	fctx, fcancel := context.WithTimeout(r.Context(), forwardDeadline)
	defer fcancel()
	out, err := http.NewRequestWithContext(fctx, http.MethodPost, pc.BaseURL+r.URL.Path, bytes.NewReader(body))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not build the request")
		return
	}
	out.Header.Set("Content-Type", "application/json")
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		out.Header.Set("Accept", "text/event-stream")
	} else {
		out.Header.Set("Accept", "application/json")
	}
	// No answer within peerHeaderTimeout cancels the call, which fails Do below.
	headerTimer := time.AfterFunc(peerHeaderTimeout, fcancel)
	resp, err := pc.HTTP.Do(out)
	headerTimer.Stop()
	if err != nil {
		if fctx.Err() != nil && r.Context().Err() == nil {
			writeErr(w, http.StatusGatewayTimeout, "peer_timeout", "the peer's gateway did not answer in time")
			return
		}
		writeErr(w, http.StatusBadGateway, "peer_unavailable", "the peer's gateway did not answer")
		return
	}
	defer resp.Body.Close()

	for _, k := range []string{"Content-Type", "Retry-After", "Cache-Control"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if rerr != nil {
			return
		}
	}
}
