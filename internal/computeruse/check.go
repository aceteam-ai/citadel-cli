package computeruse

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	healthTimeout = 5 * time.Second
	shotTimeout   = 30 * time.Second
	maxSmallBody  = 1 << 20
	maxTokenBytes = 4 << 10
	// MaxScreenshotBytes caps one decoded screenshot. Upstream allows far
	// larger inline images, so a larger one is refused rather than buffered.
	MaxScreenshotBytes = 32 << 20
	maxShotEnvelope    = MaxScreenshotBytes/3*4 + maxSmallBody
)

// Failure classes use the names from the design's failure table.
var (
	ErrCertMismatch = errors.New("controller_cert_mismatch: the guest certificate does not match the pinned key")
	ErrAuth         = errors.New("controller_auth_failed: the controller rejected the token")
	ErrUnreachable  = errors.New("guest_unreachable")
	ErrTooLarge     = errors.New("the response is larger than the size cap")
)

var pngMagic = []byte("\x89PNG\r\n\x1a\n")

// ReadToken reads the controller token from an owner-only regular file. The
// checks run on the opened descriptor, so a swap after the check is harmless.
// Scope text after a tab (upstream's scoped token lines) is ignored.
func ReadToken(path string) (string, error) {
	f, err := openNoFollow(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", errors.New("cannot inspect the token file")
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("the token file is not a regular file")
	}
	if err := checkPrivate(info); err != nil {
		return "", fmt.Errorf("the token file %w", err)
	}
	data, err := readCapped(f, maxTokenBytes)
	if err != nil {
		return "", errors.New("the token file is too large")
	}
	for _, line := range strings.Split(string(data), "\n") {
		if tok, _, _ := strings.Cut(strings.TrimSpace(line), "\t"); tok != "" {
			return tok, nil
		}
	}
	return "", errors.New("the token file holds no token")
}

func readCapped(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, ErrTooLarge
	}
	return b, nil
}

// pinnedClient trusts exactly one leaf. The handshake fails on any other key,
// so a request, and with it the bearer token, is never written to a guest
// that does not present the pinned key. It ignores proxies and redirects.
func pinnedClient(pin string) *http.Client {
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: healthTimeout}).DialContext,
		TLSHandshakeTimeout:   healthTimeout,
		ResponseHeaderTimeout: shotTimeout,
		DisableKeepAlives:     true,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// Chain and name checks are replaced by the exact key pin below.
			InsecureSkipVerify: true, //nolint:gosec
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return ErrCertMismatch
				}
				sum := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
				if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(pin)) != 1 {
					return ErrCertMismatch
				}
				return nil
			},
		},
	}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type guest struct {
	hc    *http.Client
	host  string
	token string
}

// get returns the status and a size-capped body. 401 and 403 are auth failures.
func (g guest) get(ctx context.Context, port int, path string, q url.Values, max int64, timeout time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	u := url.URL{Scheme: "https", Host: net.JoinHostPort(g.host, strconv.Itoa(port)), Path: path, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	resp, err := g.hc.Do(req)
	if err != nil {
		if errors.Is(err, ErrCertMismatch) {
			return 0, nil, ErrCertMismatch
		}
		return 0, nil, fmt.Errorf("%w: port %d: %v", ErrUnreachable, port, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return resp.StatusCode, nil, ErrAuth
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return resp.StatusCode, nil, errors.New("the controller answered with a redirect, which is refused")
	}
	body, err := readCapped(resp.Body, max)
	return resp.StatusCode, body, err
}

// ServiceStatus is one controller's readiness.
type ServiceStatus struct {
	Name   string
	Ready  bool
	Detail string
	Err    error
}

// Report is the outcome of Check.
type Report struct {
	Services        []ServiceStatus
	ScreenshotPath  string
	ScreenshotBytes int
	ScreenshotErr   error
}

// OK reports whether every service is ready and the screenshot was saved.
func (r Report) OK() bool {
	for _, s := range r.Services {
		if !s.Ready {
			return false
		}
	}
	return r.ScreenshotErr == nil && r.ScreenshotPath != ""
}

// Check probes the three controllers over pinned TLS, then saves one
// screenshot of the guest to shotPath. Upstream exposes /health/ready only on
// the computer service; browser and terminal have /health, so that is used.
func Check(ctx context.Context, t Target, token, shotPath string) Report {
	g := guest{hc: pinnedClient(t.LeafSPKISHA256), host: t.Address, token: token}
	var rep Report
	rep.Services = []ServiceStatus{
		g.computerReady(ctx, t.ComputerPort),
		g.plainHealth(ctx, "browser", t.BrowserPort),
		g.plainHealth(ctx, "terminal", t.TerminalPort),
	}
	if !rep.Services[0].Ready {
		rep.ScreenshotErr = errors.New("skipped: the computer service is not ready")
		return rep
	}
	n, err := g.screenshot(ctx, t.ComputerPort, shotPath)
	rep.ScreenshotErr = err
	if err == nil {
		rep.ScreenshotPath, rep.ScreenshotBytes = shotPath, n
	}
	return rep
}

func (g guest) computerReady(ctx context.Context, port int) ServiceStatus {
	s := ServiceStatus{Name: "computer"}
	code, body, err := g.get(ctx, port, "/health/ready", nil, maxSmallBody, healthTimeout)
	if err != nil {
		s.Err = err
		return s
	}
	if code != http.StatusOK && code != http.StatusServiceUnavailable {
		s.Err = fmt.Errorf("unexpected status %d", code)
		return s
	}
	var env struct {
		Data struct {
			Ready      bool `json:"ready"`
			Components []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"components"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &env) != nil {
		s.Err = errors.New("the readiness reply is not the expected shape")
		return s
	}
	s.Ready = code == http.StatusOK && env.Data.Ready
	for _, c := range env.Data.Components {
		if c.Status != "ready" && c.Status != "disabled" {
			s.Detail += c.Name + ": " + c.Status + "; "
		}
	}
	return s
}

func (g guest) plainHealth(ctx context.Context, name string, port int) ServiceStatus {
	s := ServiceStatus{Name: name}
	code, _, err := g.get(ctx, port, "/health", nil, maxSmallBody, healthTimeout)
	switch {
	case err != nil:
		s.Err = err
	case code == http.StatusOK:
		s.Ready = true
	default:
		s.Err = fmt.Errorf("unexpected status %d", code)
	}
	return s
}

// screenshot asks for the primary display, because the route needs a root or a
// display, then decodes an inline or artifact image, verifies its digest and
// size, and writes it 0600 through a temp file and a rename.
func (g guest) screenshot(ctx context.Context, port int, dest string) (int, error) {
	_, body, err := g.get(ctx, port, "/screenshot/screen", nil, maxSmallBody, shotTimeout)
	if err != nil {
		return 0, err
	}
	var screen struct {
		Data struct {
			Displays []struct {
				ID      string `json:"display_id"`
				Primary bool   `json:"primary"`
			} `json:"displays"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &screen) != nil || len(screen.Data.Displays) == 0 {
		return 0, errors.New("the guest reported no display")
	}
	display := screen.Data.Displays[0].ID
	for _, d := range screen.Data.Displays {
		if d.Primary {
			display = d.ID
		}
	}
	q := url.Values{"display_id": {display}, "media_type": {"image/png"}}
	code, body, err := g.get(ctx, port, "/screenshot/", q, maxShotEnvelope, shotTimeout)
	if err != nil {
		return 0, err
	}
	if code != http.StatusOK {
		return 0, fmt.Errorf("screenshot refused with status %d", code)
	}
	var env struct {
		Data struct {
			State struct {
				Image struct {
					Disposition  string `json:"disposition"`
					Base64       string `json:"base64"`
					ArtifactID   string `json:"artifact_id"`
					DecodedBytes int    `json:"decoded_bytes"`
					SHA256       string `json:"sha256"`
				} `json:"image"`
			} `json:"state"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &env) != nil {
		return 0, errors.New("the screenshot reply is not the expected shape")
	}
	img := env.Data.State.Image
	if img.DecodedBytes < 1 || img.DecodedBytes > MaxScreenshotBytes {
		return 0, ErrTooLarge
	}
	var data []byte
	switch img.Disposition {
	case "inline":
		if data, err = base64.StdEncoding.DecodeString(img.Base64); err != nil {
			return 0, errors.New("the inline image is not valid base64")
		}
	case "artifact":
		if _, data, err = g.get(ctx, port, "/artifacts/"+url.PathEscape(img.ArtifactID), nil, MaxScreenshotBytes, shotTimeout); err != nil {
			return 0, err
		}
	default:
		return 0, errors.New("the screenshot reply has an unknown image disposition")
	}
	sum := sha256.Sum256(data)
	if len(data) != img.DecodedBytes || hex.EncodeToString(sum[:]) != img.SHA256 || !bytes.HasPrefix(data, pngMagic) {
		return 0, errors.New("the screenshot does not match its reported size and digest")
	}
	return len(data), writeFile(dest, data)
}

func writeFile(dest string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".screenshot-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dest)
}
