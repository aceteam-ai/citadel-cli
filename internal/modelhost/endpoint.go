package modelhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/gateway"
)

// EngineName is how discovery and the model tools label this source.
const EngineName = "local-model"

// maxRequestBody bounds one chat request, which is buffered to read its model
// name. It leaves room for a few inline images.
const maxRequestBody = 32 << 20

const controlPrefix = "/citadel/"

// Endpoint is the host's stable HTTP surface. Unlike the node gateway's
// v1AuthMiddleware it does not admit a caller for being on loopback: every
// local account and every web page in a browser can reach a loopback port. So
// guard asks for a key on every route, and nothing about the connection or a
// forwarding header counts as a credential.
type Endpoint struct {
	host     *Host
	listener net.Listener
	names    map[string]bool // accepted Host headers
	key      [sha256.Size]byte
	control  [sha256.Size]byte
	proxy    *httputil.ReverseProxy
	stop     context.CancelFunc
}

// Listen binds the preferred loopback port, or a free one when it is taken.
// The address is not configurable: this endpoint is never reachable from
// another machine.
func Listen(preferred int) (net.Listener, error) {
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(preferred)))
	if err != nil {
		listener, err = net.Listen("tcp4", "127.0.0.1:0")
	}
	return listener, err
}

// NewEndpoint serves host on listener. key opens the model routes and is the
// one handed to agent apps; controlToken opens only the control routes, so an
// app that can chat cannot stop the host.
func NewEndpoint(host *Host, listener net.Listener, key, controlToken string) (*Endpoint, error) {
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !address.IP.IsLoopback() {
		return nil, errors.New("the model endpoint must listen on loopback")
	}
	if key == "" || controlToken == "" || key == controlToken {
		return nil, errors.New("the model endpoint needs two different keys")
	}
	port := strconv.Itoa(address.Port)
	return &Endpoint{
		host:     host,
		listener: listener,
		names:    map[string]bool{"127.0.0.1:" + port: true, "localhost:" + port: true},
		key:      sha256.Sum256([]byte(key)),
		control:  sha256.Sum256([]byte(controlToken)),
		proxy:    newEngineProxy(host.cfg.EngineKey),
	}, nil
}

// Serve answers requests and runs the host until ctx ends, a shutdown is
// requested or the host has no reason to stay. The engine is gone on return.
func (e *Endpoint) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.stop = cancel
	server := &http.Server{
		Handler:           e.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		// No write timeout: a streamed answer has no fixed length.
	}
	served := make(chan error, 1)
	go func() {
		served <- server.Serve(e.listener)
		cancel()
	}()
	e.host.Run(ctx)
	grace, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	if server.Shutdown(grace) != nil {
		_ = server.Close()
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve the model endpoint: %w", err)
	}
	return nil
}

func (e *Endpoint) handler() http.Handler {
	mux := http.NewServeMux()
	// An exact allowlist: the engine's other routes are not reachable.
	mux.HandleFunc("GET /v1/models", e.models)
	mux.HandleFunc("POST /v1/chat/completions", e.complete)
	mux.HandleFunc("POST /v1/completions", e.complete)
	mux.HandleFunc("GET "+controlPrefix+"status", e.status)
	mux.HandleFunc("POST "+controlPrefix+"load", func(w http.ResponseWriter, r *http.Request) {
		e.host.Load()
		e.status(w, r)
	})
	mux.HandleFunc("POST "+controlPrefix+"unload", func(w http.ResponseWriter, r *http.Request) {
		e.host.Unload()
		e.status(w, r)
	})
	mux.HandleFunc("POST "+controlPrefix+"shutdown", func(w http.ResponseWriter, r *http.Request) {
		e.host.Unload()
		e.status(w, r)
		e.stop()
	})
	return e.guard(mux)
}

// guard refuses, in order: a Host that is not this loopback address (DNS
// rebinding), any request a browser page made, and a missing or wrong key.
// It never sends a CORS header.
func (e *Endpoint) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !e.names[strings.ToLower(r.Host)] {
			gateway.WriteChatError(w, http.StatusForbidden, "forbidden", "unexpected Host header")
			return
		}
		if _, browser := r.Header["Origin"]; browser {
			gateway.WriteChatError(w, http.StatusForbidden, "forbidden", "web pages may not use the local model")
			return
		}
		want := e.key
		if strings.HasPrefix(r.URL.Path, controlPrefix) {
			want = e.control
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			gateway.WriteChatError(w, http.StatusUnauthorized, "invalid_api_key", "a valid API key is required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func (e *Endpoint) status(w http.ResponseWriter, _ *http.Request) { writeJSON(w, e.host.Status()) }

// models lists the hosted model whether or not it is in memory, and never
// loads it: listing models is not using one.
func (e *Endpoint) models(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"object": "list",
		"data":   []map[string]string{{"id": e.host.cfg.Model, "object": "model", "owned_by": "citadel"}},
	})
}

func (e *Endpoint) complete(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			gateway.WriteChatError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "the request is too large")
			return
		}
		gateway.WriteChatError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}
	var request struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &request) != nil {
		gateway.WriteChatError(w, http.StatusBadRequest, "invalid_request_error", "the request is not valid JSON")
		return
	}
	hosted := []gateway.ChatUpstream{{Engine: EngineName, Port: 1, Models: []string{e.host.cfg.Model}}}
	if _, _, ok := gateway.ResolveChatModel(request.Model, hosted); !ok {
		gateway.WriteChatError(w, http.StatusNotFound, "model_not_found",
			fmt.Sprintf("model %q is not running here", request.Model))
		return
	}
	port, end, st, ok := e.host.begin()
	if !ok {
		if st.State == StateFailed {
			gateway.WriteChatError(w, http.StatusServiceUnavailable, "model_failed", FailureText(st.Reason))
			return
		}
		gateway.WriteChatWarming(w, e.host.cfg.Model, st.ETASeconds, 0)
		return
	}
	defer end()
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	e.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), enginePortKey{}, port)))
}

// FailureText is the message a person sees for a failure reason.
func FailureText(reason string) string {
	if reason == ReasonOutOfMemory {
		return "Not enough memory to load this model right now. Close other GPU apps and try again, or use a smaller version."
	}
	return "The model stopped unexpectedly. Start it again, or look at the model host log for the cause."
}

type enginePortKey struct{}

// newEngineProxy forwards an admitted request to the engine with the engine's
// own key. The caller's credential, cookies and forwarding headers stop here,
// and so does anything the engine says about cross-origin access.
func newEngineProxy(engineKey string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			port, _ := p.In.Context().Value(enginePortKey{}).(int)
			p.SetURL(&url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))})
			p.Out.Header.Del("Cookie")
			p.Out.Header.Set("Authorization", "Bearer "+engineKey)
		},
		ModifyResponse: func(r *http.Response) error {
			for name := range r.Header {
				if strings.HasPrefix(name, "Access-Control-") || name == "Set-Cookie" {
					r.Header.Del(name)
				}
			}
			return nil
		},
		Transport:     &http.Transport{Proxy: nil, IdleConnTimeout: 30 * time.Second},
		FlushInterval: -1, // streamed tokens go out as they arrive
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			gateway.WriteChatError(w, http.StatusBadGateway, "upstream_error", "the model stopped while answering")
		},
	}
}
