package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// Limits for a FINETUNE_START dataset fetched from dataset_url
// (citadel-cli#1093). The backend already checks the URL; the node still
// enforces its own address, size and format rules before anything trains.
const (
	MaxFineTuneDatasetBytes      int64 = 1 << 30 // 1 GiB
	MaxFineTuneDatasetLineBytes        = 4 << 20 // one JSONL record
	fineTuneDatasetFetchTimeout        = 30 * time.Minute
	fineTuneDatasetHeaderTimeout       = 30 * time.Second
)

// fineTuneDatasetFetcher downloads a dataset_url into a private staging file.
// blocked decides which resolved addresses are refused; production uses
// browserurl.BlockedAddr (every non-public address). Tests swap it and
// tlsConfig to reach an httptest TLS server on loopback; a nil tlsConfig uses
// the system roots.
type fineTuneDatasetFetcher struct {
	blocked   func(netip.Addr) bool
	resolve   func(ctx context.Context, host string) ([]netip.Addr, error)
	tlsConfig *tls.Config
	maxBytes  int64
}

func defaultFineTuneDatasetFetcher() *fineTuneDatasetFetcher {
	return &fineTuneDatasetFetcher{
		blocked: browserurl.BlockedAddr,
		resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		maxBytes: MaxFineTuneDatasetBytes,
	}
}

// checkFineTuneDatasetURL refuses anything but a plain https URL. The error
// text never contains the URL: a presigned URL carries its credential in the
// query string.
func checkFineTuneDatasetURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return nil, errors.New("FINETUNE_START: dataset_url must be an https URL without credentials in the authority")
	}
	return u, nil
}

// dial resolves host itself and refuses the connection unless every answer
// is allowed, then dials the first answer. Dialing the checked address (not
// the name) keeps a rebinding resolver from swapping in a private address.
func (f *fineTuneDatasetFetcher) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var addrs []netip.Addr
	if literal, parseErr := netip.ParseAddr(host); parseErr == nil {
		addrs = []netip.Addr{literal}
	} else {
		addrs, err = f.resolve(ctx, host)
		if err != nil {
			return nil, errors.New("FINETUNE_START: dataset host did not resolve")
		}
	}
	if len(addrs) == 0 {
		return nil, errors.New("FINETUNE_START: dataset host did not resolve")
	}
	for _, a := range addrs {
		if f.blocked(a.Unmap()) || f.blocked(a) {
			return nil, errors.New("FINETUNE_START: dataset host resolves to a non-public address")
		}
	}
	var d net.Dialer
	return d.DialContext(ctx, network, net.JoinHostPort(addrs[0].Unmap().String(), port))
}

func (f *fineTuneDatasetFetcher) client() *http.Client {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if f.tlsConfig != nil {
		tlsConfig = f.tlsConfig.Clone()
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           f.dial,
			TLSClientConfig:       tlsConfig,
			TLSHandshakeTimeout:   fineTuneDatasetHeaderTimeout,
			ResponseHeaderTimeout: fineTuneDatasetHeaderTimeout,
			ForceAttemptHTTP2:     true,
			DisableCompression:    true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("FINETUNE_START: dataset_url redirects are refused")
		},
	}
}

// Fetch downloads raw into dir/<jobID>.jsonl (0600, created fresh) and returns
// its path. The file is checked as JSONL (every non-blank line one JSON
// object, valid UTF-8, at least one record) before it is published; any
// failure removes the partial file.
func (f *fineTuneDatasetFetcher) Fetch(ctx context.Context, raw, dir, jobID string) (string, error) {
	u, err := checkFineTuneDatasetURL(raw)
	if err != nil {
		return "", err
	}
	if !fineTuneID.MatchString(jobID) {
		return "", errors.New("FINETUNE_START: invalid job id")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, fineTuneDatasetFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", errors.New("FINETUNE_START: dataset_url request could not be built")
	}
	resp, err := f.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("FINETUNE_START: dataset download from %s failed: %w", u.Hostname(), redactURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("FINETUNE_START: dataset download from %s returned HTTP %d", u.Hostname(), resp.StatusCode)
	}
	if resp.ContentLength > f.maxBytes {
		return "", fmt.Errorf("FINETUNE_START: dataset is %d bytes, over the %d byte limit", resp.ContentLength, f.maxBytes)
	}
	final := filepath.Join(dir, jobID+".jsonl")
	tmp, err := os.CreateTemp(dir, ".dataset-*.part")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	published := false
	defer func() {
		if !published {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		return "", err
	}
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, f.maxBytes+1))
	if err != nil {
		return "", fmt.Errorf("FINETUNE_START: dataset download from %s failed: %w", u.Hostname(), redactURLError(err))
	}
	if n > f.maxBytes {
		return "", fmt.Errorf("FINETUNE_START: dataset is over the %d byte limit", f.maxBytes)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if err := validateFineTuneJSONL(tmp); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, final); err != nil {
		return "", err
	}
	published = true
	return final, nil
}

// redactURLError drops the *url.Error wrapper, whose text repeats the full
// request URL (and so a presigned credential).
func redactURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// validateFineTuneJSONL requires valid UTF-8, every non-blank line a single
// JSON object no longer than MaxFineTuneDatasetLineBytes, and at least one
// record. Error text names the line number only, never its content.
func validateFineTuneJSONL(r io.Reader) error {
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64*1024), MaxFineTuneDatasetLineBytes)
	records, line := 0, 0
	for scan.Scan() {
		line++
		b := bytes.TrimSpace(scan.Bytes())
		if len(b) == 0 {
			continue
		}
		if !utf8.Valid(b) {
			return fmt.Errorf("FINETUNE_START: dataset line %d is not valid UTF-8", line)
		}
		if b[0] != '{' {
			return fmt.Errorf("FINETUNE_START: dataset line %d is not a JSON object", line)
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		var obj map[string]json.RawMessage
		if err := dec.Decode(&obj); err != nil {
			return fmt.Errorf("FINETUNE_START: dataset line %d is not a JSON object", line)
		}
		if _, err := dec.Token(); err != io.EOF {
			return fmt.Errorf("FINETUNE_START: dataset line %d is not a JSON object", line)
		}
		records++
	}
	if err := scan.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return fmt.Errorf("FINETUNE_START: dataset line %d is over the %d byte limit", line+1, MaxFineTuneDatasetLineBytes)
		}
		return err
	}
	if records == 0 {
		return errors.New("FINETUNE_START: dataset has no records")
	}
	return nil
}

// fineTuneDatasetSource reports which dataset source the payload names. Exactly
// one of dataset_url and dataset_node_path must be present.
func fineTuneDatasetSource(payload map[string]any) (rawURL string, isURL bool, err error) {
	_, hasPath := payload["dataset_node_path"]
	urlValue, hasURL := payload["dataset_url"]
	if hasURL && hasPath {
		return "", false, errors.New("FINETUNE_START: dataset_url and dataset_node_path are mutually exclusive")
	}
	if !hasURL {
		return "", false, nil
	}
	s, ok := urlValue.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", false, errors.New("FINETUNE_START: dataset_url must be a string")
	}
	if _, err := checkFineTuneDatasetURL(s); err != nil {
		return "", false, err
	}
	return s, true, nil
}
