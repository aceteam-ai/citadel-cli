package meshclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"
)

const (
	// DefaultMaxInFlight is how many chat requests one listener (the unix socket,
	// or one loopback lane) serves at once. Each listener has its own, so a lane
	// that is saturated, or held open by a slow client, cannot take slots from
	// another.
	DefaultMaxInFlight = 8
	// DefaultBodyReadTimeout bounds how long a client may take to send its
	// request body once a slot is held. A client that sends headers and then
	// stalls frees its slot at this deadline.
	DefaultBodyReadTimeout = 30 * time.Second
)

// limitHandler is the per-listener admission to the forwarding handler: it takes
// one of the listener's own slots, reads the whole request body under a deadline,
// and only then lets the request through. The slot is held while the body is
// read (so memory is bounded by slots x MaxRequestBytes per listener) and while
// the request is forwarded; the read deadline is what keeps a stalled client
// from holding it.
type limitHandler struct {
	next        http.Handler
	sem         chan struct{}
	bodyTimeout time.Duration
}

// newLimitHandler wraps next. Zero values select the defaults.
func newLimitHandler(next http.Handler, maxInFlight int, bodyTimeout time.Duration) http.Handler {
	if maxInFlight <= 0 {
		maxInFlight = DefaultMaxInFlight
	}
	if bodyTimeout <= 0 {
		bodyTimeout = DefaultBodyReadTimeout
	}
	return &limitHandler{next: next, sem: make(chan struct{}, maxInFlight), bodyTimeout: bodyTimeout}
}

func (h *limitHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A request the forwarding handler refuses without reading a body (unknown
	// path, wrong method) takes no slot.
	if !allowedPaths[r.URL.Path] || r.Method != http.MethodPost {
		h.next.ServeHTTP(w, r)
		return
	}
	select {
	case h.sem <- struct{}{}:
		defer func() { <-h.sem }()
	default:
		writeErr(w, http.StatusTooManyRequests, "busy", "too many mesh chat requests in flight")
		return
	}
	rc := http.NewResponseController(w)
	// Best effort: a writer without deadline support (a test recorder) has no
	// connection to stall.
	_ = rc.SetReadDeadline(time.Now().Add(h.bodyTimeout))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBytes))
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil {
		var tooLarge *http.MaxBytesError
		var nerr net.Error
		switch {
		case errors.As(err, &tooLarge):
			writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
		case errors.As(err, &nerr) && nerr.Timeout():
			w.Header().Set("Connection", "close")
			writeErr(w, http.StatusRequestTimeout, "request_timeout", "the request body was not received in time")
		default:
			writeErr(w, http.StatusBadRequest, "invalid_request", "request body unreadable")
		}
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	// Later stages (the pinned-model check, the forwarder) use these bytes
	// instead of reading the body again, so a slot holds one copy of it.
	h.next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), bodyKey{}, body)))
}

// bodyKey carries the request body already read under the listener's deadline.
type bodyKey struct{}

// readBody returns the request body, bounded by MaxRequestBytes. When the
// listener's limitHandler has already read it (under its deadline and slot), that
// copy is returned and the body is not read again. A caller that is not behind a
// limitHandler (a unit test) reads it here.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if b, ok := r.Context().Value(bodyKey{}).([]byte); ok {
		return b, nil
	}
	return io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBytes))
}
