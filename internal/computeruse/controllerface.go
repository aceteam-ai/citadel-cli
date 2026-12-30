package computeruse

// controllerface.go is the broker's guest side (design sections 3, 6 and 7 of
// citadel-cli#1214 S7): the one place the sandboxed agent reaches the guest's
// three controllers. It is a per-run http.Handler with no listener of its own.
// A request is judged in a fixed order: the per-run stand-in credential, the
// route (service prefix, then an exact allowlist), the approval gate, the real
// controller token, and only then the ledger record, which is written BEFORE
// the call is forwarded and refuses the call when it cannot be written.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Controller services, the first path segment the agent's service URLs carry.
const (
	ServiceComputer = "computer"
	ServiceBrowser  = "browser"
	ServiceTerminal = "terminal"
)

// Approval modes (design section 7). The empty value is ask.
const (
	ModeObserve = "observe"
	ModeAsk     = "ask"
	ModeAuto    = "auto"
)

const (
	// ApprovalWindowTTL is how long one approve decision opens act-class calls.
	ApprovalWindowTTL     = 15 * time.Minute
	controllerMaxRequest  = 8 << 20
	controllerMaxQuery    = 2048
	controllerDeadline    = 5 * time.Minute
	controllerMaxCalls    = 20000
	controllerDialTimeout = 5 * time.Second
	outcomeRefused        = "refused"
)

var (
	// ErrControllerFaceConfig means the controller face was configured unsafely.
	ErrControllerFaceConfig = errors.New("computer-use controller face configuration refused")
	// ErrAddressRefused is a dial to anything but the registered guest, or to
	// this node's own or the hypervisor's address.
	ErrAddressRefused = errors.New("target_address_refused: the address is not the registered guest")
)

var routeIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// controllerRoutes is the exact allowlist, taken from the upstream controller
// routers (NVIDIA/NOCA controllers/*/api and each service's main.py, read at
// commit 0807956d52a0da2664259973ceb5d1e9122dd00f). Routes the allowlist leaves
// out (/debug/*, /, /test, /status) are refused. A route
// not listed is refused, never guessed. "observe" routes only read; "act"
// routes can change the guest. {id} stands for one path segment.
//   - computer: read_routes.py, health_routes.py, diagnostic_routes.py (observe);
//     action_routes.py (act: /actions, /accessibility/action, /mouse/*, /keyboard/*).
//   - browser: state_routes.py, download_routes.py, session list/count and
//     get_dropdown_options (observe); navigation_routes.py, session initiate and
//     cleanup, the other interaction routes (act). copy_element_text writes the
//     guest clipboard, so it is act.
//   - terminal: operation_routes.py reads, command_routes.py working-directory GET
//     and file read/is-directory/exists (observe); command execute, execute-async,
//     working-directory POST, file write, operation cancel and cleanup (act).
var controllerRoutes = func() map[string]string {
	m := map[string]string{}
	add := func(class, service string, routes ...string) {
		for _, r := range routes {
			m[service+" "+r] = class
		}
	}
	add(ClassObserve, ServiceComputer, "GET /health/live", "GET /health/ready", "GET /accessibility/windows",
		"GET /accessibility/roots", "GET /accessibility/capabilities", "GET /accessibility/diagnostics",
		"GET /screenshot/", "GET /screenshot/screen", "GET /screenshot/capabilities", "GET /artifacts/{id}",
		"POST /accessibility/snapshot", "POST /accessibility/search", "POST /accessibility/expand",
		"POST /accessibility/inspect", "POST /accessibility/read-text")
	add(ClassAct, ServiceComputer, "POST /actions", "POST /accessibility/action", "POST /mouse/click",
		"POST /mouse/moveTo", "POST /mouse/drag", "POST /mouse/scroll", "POST /keyboard/type",
		"POST /keyboard/keyPress", "POST /keyboard/hotkey", "POST /keyboard/keyDownUp")
	add(ClassObserve, ServiceBrowser, "GET /health", "GET /session/list", "GET /session/count",
		"GET /interaction/clipboard/{id}", "POST /state/get_page_content", "POST /state/get_current_state",
		"POST /download/get_status", "POST /download/get_all", "POST /download/get_progress",
		"POST /interaction/get_dropdown_options")
	add(ClassAct, ServiceBrowser, "POST /session/initiate", "POST /session/cleanup", "POST /navigation/go_to_url",
		"POST /navigation/go_back", "POST /navigation/refresh", "POST /navigation/scroll_to_text",
		"POST /navigation/create_new_tab", "POST /navigation/switch_tab", "POST /navigation/close_tab",
		"POST /interaction/click_element", "POST /interaction/input_text", "POST /interaction/scroll",
		"POST /interaction/select_dropdown_option", "POST /interaction/copy_element_text",
		"POST /interaction/paste_text", "DELETE /interaction/clipboard/{id}")
	add(ClassObserve, ServiceTerminal, "GET /health", "GET /command/working-directory", "GET /operation/",
		"GET /operation/{id}", "POST /operation/output", "POST /operation/state", "POST /file/read",
		"POST /file/is-directory", "POST /file/exists")
	add(ClassAct, ServiceTerminal, "POST /command/execute", "POST /command/execute-async",
		"POST /command/working-directory", "POST /file/write", "DELETE /operation/{id}", "POST /operation/cleanup")
	return m
}()

// ClassifyRoute returns ClassObserve or ClassAct for a service, method and
// controller path, or ok=false for a route the allowlist does not name.
func ClassifyRoute(service, method, path string) (class string, ok bool) {
	if c, ok := controllerRoutes[service+" "+method+" "+path]; ok {
		return c, true
	}
	for _, p := range []string{"/artifacts/", "/interaction/clipboard/", "/operation/"} {
		if id, found := strings.CutPrefix(path, p); found && routeIDRE.MatchString(id) {
			c, ok := controllerRoutes[service+" "+method+" "+p+"{id}"]
			return c, ok
		}
	}
	return "", false
}

// ControllerFaceConfig is one run's controller face. The agent's service URLs
// carry the service as a path prefix (/computer, /browser, /terminal).
type ControllerFaceConfig struct {
	RunID  string
	Target Target
	// Ledger is the run's action ledger; every forwarded call is written to it
	// first.
	Ledger *Ledger
	// Mode is observe, ask or auto; empty is ask. A caller sets auto only from
	// a human's choice for this one run; nothing here can tell who asked.
	Mode string
	// OwnAddr reports whether an address belongs to this node (cmd passes
	// platformLocalAddress). It is required and an error refuses the dial.
	OwnAddr func(netip.Addr) (bool, error)
	// HypervisorAddrs are addresses the guest face must never reach. They are IP
	// addresses; a hypervisor configured by name is resolved by the caller.
	HypervisorAddrs []netip.Addr
	// Resolve looks up a host name target; nil uses the system resolver.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	Now     func() time.Time

	MaxBodyBytes int64
	Deadline     time.Duration
	MaxCalls     int
}

// ControllerFace is the per-run guest-facing handler.
type ControllerFace struct {
	cfg    ControllerFaceConfig
	mode   string
	cred   []byte
	ports  map[int]bool
	client *http.Client
	hyper  map[netip.Addr]bool

	mu      sync.Mutex
	calls   int
	refused int
	closed  bool
	reqID   string
	until   time.Time
}

// NewControllerFace validates cfg. A target that fails S7.1's Validate, a
// missing ledger or own-address check, or an unknown mode is refused here.
func NewControllerFace(cfg ControllerFaceConfig) (*ControllerFace, error) {
	if cfg.Mode == "" {
		cfg.Mode = ModeAsk
	}
	if cfg.Mode != ModeObserve && cfg.Mode != ModeAsk && cfg.Mode != ModeAuto {
		return nil, ErrControllerFaceConfig
	}
	if cfg.Target.Validate() != nil || cfg.Ledger == nil || cfg.OwnAddr == nil || cfg.RunID == "" {
		return nil, ErrControllerFaceConfig
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = controllerMaxRequest
	}
	if cfg.Deadline <= 0 {
		cfg.Deadline = controllerDeadline
	}
	if cfg.MaxCalls <= 0 {
		cfg.MaxCalls = controllerMaxCalls
	}
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, ErrControllerFaceConfig
	}
	t := cfg.Target
	f := &ControllerFace{cfg: cfg, mode: cfg.Mode, cred: []byte("cu-ctl-" + hex.EncodeToString(raw[:])),
		ports: map[int]bool{t.ComputerPort: true, t.BrowserPort: true, t.TerminalPort: true}, hyper: map[netip.Addr]bool{}}
	for _, a := range cfg.HypervisorAddrs {
		f.hyper[a.Unmap()] = true
	}
	f.client = pinnedClient(t.LeafSPKISHA256)
	tr := f.client.Transport.(*http.Transport)
	tr.DialContext = f.dial
	tr.ResponseHeaderTimeout = cfg.Deadline
	return f, nil
}

// Credential is the per-run stand-in the agent presents. It is checked here
// and means nothing anywhere else.
func (f *ControllerFace) Credential() string { return string(f.cred) }

// Refused counts requests turned away before the guest.
func (f *ControllerFace) Refused() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refused
}

// OpenApprovalWindow records an approve decision: act-class calls are allowed
// for ApprovalWindowTTL from now, each call tagged with requestID. A later
// approve replaces the window. It is the hook the job and CLI call after a
// human approves; it is refused in observe mode and after Close. In auto mode
// the window is the whole run and this is a no-op.
func (f *ControllerFace) OpenApprovalWindow(requestID string) error {
	if !tokenRE.MatchString(requestID) {
		return errors.New("the approval request id must be a short token")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.mode == ModeObserve {
		return errors.New("this run cannot take an approval")
	}
	f.reqID, f.until = requestID, f.cfg.Now().Add(ApprovalWindowTTL)
	return nil
}

// CloseApprovalWindow ends the window at once (a deny, a pause).
func (f *ControllerFace) CloseApprovalWindow() {
	f.mu.Lock()
	f.reqID, f.until = "", time.Time{}
	f.mu.Unlock()
}

// Close ends the run: every later request is refused and the window is gone.
func (f *ControllerFace) Close() {
	f.mu.Lock()
	f.closed = true
	f.reqID, f.until = "", time.Time{}
	f.mu.Unlock()
}

// permit decides one call. It returns the request id the call rides on, or a
// refusal code.
func (f *ControllerFace) permit(class string) (reqID, refusal string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.closed:
		return "", "run_closed"
	case class == ClassObserve, f.mode == ModeAuto:
		return "", ""
	case f.mode == ModeObserve:
		return "", "observe_only"
	case f.reqID == "" || !f.cfg.Now().Before(f.until):
		return "", "approval_required"
	}
	return f.reqID, ""
}

func (f *ControllerFace) refuse(w http.ResponseWriter, status int, code string) {
	f.mu.Lock()
	f.refused++
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":{"type":"`+code+`"}}`)
}

func (f *ControllerFace) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") ||
		subtle.ConstantTimeCompare([]byte(auth[0][len("Bearer "):]), f.cred) != 1 ||
		len(r.Header.Values("X-Api-Key")) != 0 {
		f.refuse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	service, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	path = "/" + path
	if r.URL.RawPath != "" || strings.Contains(path, "//") || strings.Contains(path, "/.") || len(r.URL.RawQuery) > controllerMaxQuery {
		f.refuse(w, http.StatusBadRequest, "bad_path")
		return
	}
	class, ok := ClassifyRoute(service, r.Method, path)
	if !ok {
		f.refuse(w, http.StatusNotFound, "route_not_permitted")
		return
	}
	// Every classified request counts, refused or forwarded, so a looping
	// agent cannot grow the ledger without bound.
	f.mu.Lock()
	over := f.calls >= f.cfg.MaxCalls
	f.calls++
	f.mu.Unlock()
	if over {
		f.refuse(w, http.StatusTooManyRequests, "call_limit")
		return
	}
	if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		f.refuse(w, http.StatusUnsupportedMediaType, "content_encoding_not_permitted")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, f.cfg.MaxBodyBytes))
	if err != nil {
		f.refuse(w, http.StatusRequestEntityTooLarge, "request_too_large")
		return
	}
	route := path
	if r.URL.RawQuery != "" {
		route += "?" + r.URL.RawQuery
	}
	entry := Entry{Kind: KindCall, Service: service, Method: r.Method, Route: route, Class: class, ApprovalMode: f.mode}
	if len(body) > 0 {
		entry.BodySHA256, entry.BodyLen = HashBody(body)
	}
	reqID, refusal := f.permit(class)
	entry.RequestID = reqID
	if refusal != "" {
		f.recordRefusal(entry)
		f.refuse(w, http.StatusForbidden, refusal)
		return
	}
	token, err := ReadToken(f.cfg.Target.TokenFile)
	if err != nil {
		f.refuse(w, http.StatusBadGateway, "controller_token_unavailable")
		return
	}
	// The ledger record is written first. Any error here is a refusal: nothing
	// has been sent to the guest.
	call, err := f.cfg.Ledger.Append(entry)
	if err != nil {
		f.refuse(w, http.StatusServiceUnavailable, "ledger_unavailable")
		return
	}
	status, code, ctype, resp := f.forward(r.Context(), service, r.Method, path, r.URL.RawQuery, body, token)
	res := Entry{Kind: KindResult, Service: service, Method: r.Method, Route: route, Class: class, ApprovalMode: f.mode,
		RequestID: reqID, PendingSeq: call.Seq, Status: status, Outcome: "forwarded"}
	if code != "" {
		res.Outcome = "error"
		if code == "target_address_refused" {
			res.Outcome = outcomeRefused
		}
	}
	if len(resp) > 0 {
		res.BodySHA256, res.BodyLen = HashBody(resp)
	}
	if _, err := f.cfg.Ledger.Append(res); err != nil {
		f.refuse(w, http.StatusBadGateway, "ledger_unavailable")
		return
	}
	if code != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":{"type":"`+code+`"}}`)
		return
	}
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	w.WriteHeader(status)
	_, _ = w.Write(resp)
}

// recordRefusal writes a call and a refused result for a call turned away at
// the approval gate, so probing for act routes shows in the ledger. It is
// best effort: the call is refused either way.
func (f *ControllerFace) recordRefusal(e Entry) {
	call, err := f.cfg.Ledger.Append(e)
	if err != nil {
		return
	}
	e.Kind, e.PendingSeq, e.Outcome, e.BodySHA256, e.BodyLen = KindResult, call.Seq, outcomeRefused, "", 0
	_, _ = f.cfg.Ledger.Append(e)
}

// forward builds the guest request fresh: only the real token, a content type
// when there is a body, and the registered address and port. It returns the
// guest's status and buffered, size-capped body, or an error code.
func (f *ControllerFace) forward(ctx context.Context, service, method, path, query string, body []byte, token string) (int, string, string, []byte) {
	ctx, cancel := context.WithTimeout(ctx, f.cfg.Deadline)
	defer cancel()
	t := f.cfg.Target
	port := map[string]int{ServiceComputer: t.ComputerPort, ServiceBrowser: t.BrowserPort, ServiceTerminal: t.TerminalPort}[service]
	u := url.URL{Scheme: "https", Host: net.JoinHostPort(t.Address, strconv.Itoa(port)), Path: path, RawQuery: query}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, "bad_request", "", nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, ErrCertMismatch):
			return 0, "controller_cert_mismatch", "", nil
		case errors.Is(err, ErrAddressRefused):
			return 0, "target_address_refused", "", nil
		}
		return 0, "guest_unreachable", "", nil
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return resp.StatusCode, "controller_auth_failed", "", nil
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return resp.StatusCode, "controller_redirect_refused", "", nil
	}
	data, err := readCapped(resp.Body, maxShotEnvelope)
	if err != nil {
		return resp.StatusCode, "response_too_large", "", nil
	}
	return resp.StatusCode, "", resp.Header.Get("Content-Type"), data
}

// dial is the only way the face reaches the network. It connects to the
// registered address on the three registered ports and nothing else, resolves
// a host name itself and refuses every answer that is this node or the
// hypervisor, then dials the checked IP so a rebinding answer cannot differ.
func (f *ControllerFace) dial(ctx context.Context, _ string, addr string) (net.Conn, error) {
	host, ps, err := net.SplitHostPort(addr)
	port, perr := strconv.Atoi(ps)
	if err != nil || perr != nil || host != f.cfg.Target.Address || !f.ports[port] {
		return nil, ErrAddressRefused
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else if f.cfg.Resolve != nil {
		ips, err = f.cfg.Resolve(ctx, host)
	} else {
		ips, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}
	if err != nil || len(ips) == 0 {
		return nil, ErrUnreachable
	}
	for i, ip := range ips {
		ips[i] = ip.Unmap()
		own, oerr := f.cfg.OwnAddr(ips[i])
		if oerr != nil || own || f.hyper[ips[i]] {
			return nil, ErrAddressRefused
		}
	}
	var last error
	for _, ip := range ips {
		c, err := (&net.Dialer{Timeout: controllerDialTimeout}).DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), ps))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}
