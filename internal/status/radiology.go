package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// RadiologyHealth is the optional heartbeat block for the radiology catalog
// module (citadel-cli#1304, C8 health half). It reports whether the node-local
// Orthanc answers an AUTHENTICATED GET /system on its loopback port, which the
// catalog health check (transport liveness, 401/403 counts as answering) does
// not prove. Every value is a fixed token: no URL, credential, response body,
// Orthanc version or error text is carried.
//
// Additive/omitempty: a node without the radiology module wires no monitor, so
// NodeStatus.Radiology stays nil and the heartbeat is unchanged.
type RadiologyHealth struct {
	Orthanc RadiologyComponentHealth `json:"orthanc"`
	// Bridge is always "absent" in this slice: the C1 module ships no bridge.
	// It is reported explicitly so a consumer never reads a missing field as
	// "bridge healthy".
	Bridge RadiologyComponentHealth `json:"bridge"`
	// UpdatedAt is when the monitor last finished a probe.
	UpdatedAt time.Time `json:"updated_at"`
}

// RadiologyComponentHealth is one component's state plus a fixed reason.
type RadiologyComponentHealth struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// Radiology component states.
const (
	RadiologyStateHealthy   = "healthy"
	RadiologyStateUnhealthy = "unhealthy"
	RadiologyStateUnknown   = "unknown"
	RadiologyStateAbsent    = "absent"
)

// Radiology Orthanc probe reasons. This is the closed set the heartbeat may
// carry; radiologyReasons pins it.
const (
	RadiologyReasonOK                    = "ok"
	RadiologyReasonCredentialUnavailable = "credential_unavailable"
	RadiologyReasonUnreachable           = "unreachable"
	RadiologyReasonTimeout               = "timeout"
	RadiologyReasonAuthRejected          = "auth_rejected"
	RadiologyReasonRedirectRefused       = "redirect_refused"
	RadiologyReasonHTTPStatus            = "unexpected_status"
	RadiologyReasonBodyTooLarge          = "body_too_large"
	RadiologyReasonInvalidBody           = "invalid_body"
	RadiologyReasonNotInModule           = "not_in_module"
)

var radiologyReasons = map[string]struct{}{
	RadiologyReasonOK: {}, RadiologyReasonCredentialUnavailable: {},
	RadiologyReasonUnreachable: {}, RadiologyReasonTimeout: {},
	RadiologyReasonAuthRejected: {}, RadiologyReasonRedirectRefused: {},
	RadiologyReasonHTTPStatus: {}, RadiologyReasonBodyTooLarge: {},
	RadiologyReasonInvalidBody: {}, RadiologyReasonNotInModule: {},
}

// radiologyOrthancUser is the fixed HTTP user the module's compose configures.
const radiologyOrthancUser = "orthanc"

// radiologyMaxBody matches the in-container healthcheck's bound.
const radiologyMaxBody = 64 << 10

// radiologyProbeTimeout bounds one whole probe.
const radiologyProbeTimeout = 5 * time.Second

// RadiologyMonitorConfig wires a RadiologyMonitor.
type RadiologyMonitorConfig struct {
	// Port is Orthanc's loopback HTTP host port. The probe dials only
	// 127.0.0.1 on this port.
	Port int
	// Password returns the module's generated HTTP secret. ok=false or an
	// error reports credential_unavailable; neither is logged or reported.
	Password func() (password string, ok bool, err error)
	// Now and Dial are test seams; nil means time.Now and a plain dialer.
	Now  func() time.Time
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// RadiologyMonitor caches the last authenticated Orthanc probe. Reconcile runs
// one probe at a time; Snapshot never probes, so the heartbeat path does no I/O.
type RadiologyMonitor struct {
	cfg     RadiologyMonitorConfig
	client  *http.Client
	running atomic.Bool

	mu   sync.Mutex
	last *RadiologyHealth
}

// NewRadiologyMonitor builds a monitor. It never probes until Reconcile.
func NewRadiologyMonitor(cfg RadiologyMonitorConfig) *RadiologyMonitor {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	dial := cfg.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: radiologyProbeTimeout}).DialContext
	}
	want := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	transport := &http.Transport{
		// No proxy: ambient HTTP(S)_PROXY must never receive the credential.
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != want {
				return nil, errors.New("radiology probe refuses a non-loopback address")
			}
			return dial(ctx, network, addr)
		},
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: radiologyProbeTimeout,
	}
	return &RadiologyMonitor{
		cfg: cfg,
		client: &http.Client{
			Transport: transport,
			Timeout:   radiologyProbeTimeout,
			// Never follow a redirect: the Authorization header must not leave
			// the pinned loopback endpoint, and a redirect is not a healthy answer.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Snapshot returns a copy of the last probe result, or nil before the first.
func (m *RadiologyMonitor) Snapshot() *RadiologyHealth {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil {
		return nil
	}
	cp := *m.last
	return &cp
}

// Reconcile runs one probe and caches its result. A call made while another
// probe is still running returns at once, so a hung Orthanc costs at most one
// goroutine however often the heartbeat ticks.
func (m *RadiologyMonitor) Reconcile(ctx context.Context) {
	if m == nil || !m.running.CompareAndSwap(false, true) {
		return
	}
	defer m.running.Store(false)
	orthanc := m.probe(ctx)
	h := &RadiologyHealth{
		Orthanc:   orthanc,
		Bridge:    RadiologyComponentHealth{State: RadiologyStateAbsent, Reason: RadiologyReasonNotInModule},
		UpdatedAt: m.cfg.Now().UTC(),
	}
	m.mu.Lock()
	m.last = h
	m.mu.Unlock()
}

func (m *RadiologyMonitor) probe(ctx context.Context) RadiologyComponentHealth {
	unhealthy := func(reason string) RadiologyComponentHealth {
		return RadiologyComponentHealth{State: RadiologyStateUnhealthy, Reason: reason}
	}
	if m.cfg.Password == nil {
		return RadiologyComponentHealth{State: RadiologyStateUnknown, Reason: RadiologyReasonCredentialUnavailable}
	}
	password, ok, err := m.cfg.Password()
	if err != nil || !ok || password == "" {
		return RadiologyComponentHealth{State: RadiologyStateUnknown, Reason: RadiologyReasonCredentialUnavailable}
	}
	ctx, cancel := context.WithTimeout(ctx, radiologyProbeTimeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d/system", m.cfg.Port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return unhealthy(RadiologyReasonUnreachable)
	}
	req.SetBasicAuth(radiologyOrthancUser, password)
	resp, err := m.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			return unhealthy(RadiologyReasonTimeout)
		}
		return unhealthy(RadiologyReasonUnreachable)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return unhealthy(RadiologyReasonAuthRejected)
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return unhealthy(RadiologyReasonRedirectRefused)
	case resp.StatusCode != http.StatusOK:
		return unhealthy(RadiologyReasonHTTPStatus)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, radiologyMaxBody+1))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			return unhealthy(RadiologyReasonTimeout)
		}
		return unhealthy(RadiologyReasonUnreachable)
	}
	if len(body) > radiologyMaxBody {
		return unhealthy(RadiologyReasonBodyTooLarge)
	}
	var sys struct {
		Version json.RawMessage `json:"Version"`
	}
	if err := json.Unmarshal(body, &sys); err != nil {
		return unhealthy(RadiologyReasonInvalidBody)
	}
	var version string
	if err := json.Unmarshal(sys.Version, &version); err != nil || version == "" {
		return unhealthy(RadiologyReasonInvalidBody)
	}
	return RadiologyComponentHealth{State: RadiologyStateHealthy, Reason: RadiologyReasonOK}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
