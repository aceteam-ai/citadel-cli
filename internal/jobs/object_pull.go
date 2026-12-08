package jobs

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/coordinatorfetch"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

const objectPullMaxBytes int64 = 2 << 30

func objectPullHeadroom(maxBytes int64) uint64 {
	margin := uint64(diskSafetyMarginBytes)
	if percentage := uint64(maxBytes) / 10; percentage > margin {
		margin = percentage
	}
	return margin
}

// ObjectPullHandler streams a private HTTPS object into the workspace. It
// never includes the URL, destination, response, or transport error in output.
type ObjectPullHandler struct {
	WorkspaceDir     string
	RequiredQueue    string // exact transport-bound per-node queue; empty only in direct tests or pinned storage source
	Disabled         bool
	Enabled          func() bool
	allowIP          func(net.IP, bool) error // test seam; production uses the public-IP policy
	testTLSConfig    *tls.Config
	freeBytes        func(string) (uint64, error)        // test seam; production probes the workspace filesystem
	reserveBytes     func(*os.File, int64) (bool, error) // test seam; production reserves the anonymous staging inode
	transferTimeout  time.Duration                       // test seam; production scales with max_bytes
	storageOnce      sync.Once
	storageAvailable bool
}

func NewObjectPullHandler(workspace string) *ObjectPullHandler {
	return &ObjectPullHandler{WorkspaceDir: workspace}
}

func (h *ObjectPullHandler) Configured() bool {
	h.storageOnce.Do(func() { h.storageAvailable = fileFetchStorageSupported(h.WorkspaceDir) })
	return h.storageAvailable
}

type objectPullError struct{ reason string }

func (e *objectPullError) Error() string {
	return fmt.Sprintf(`{"reason":%q,"message":"OBJECT_PULL refused"}`, e.reason)
}

func (e *objectPullError) transferRefusalReason() string { return e.reason }

func objectPullRefusal(reason string) error { return &objectPullError{reason: reason} }

func objectPullURL(raw string) (*url.URL, error) {
	if len(raw) == 0 || len(raw) > 8192 {
		return nil, objectPullRefusal("invalid_url")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return nil, objectPullRefusal("invalid_url")
	}
	return u, nil
}

func (h *ObjectPullHandler) Execute(ctx JobContext, job *nexus.Job) ([]byte, error) {
	if h.RequiredQueue != "" && (job == nil || job.SourceQueue != h.RequiredQueue) {
		return nil, objectPullRefusal("invalid_source_queue")
	}
	if (h.Enabled != nil && !h.Enabled()) || (h.Enabled == nil && h.Disabled) {
		return nil, objectPullRefusal("files_disabled")
	}
	if ctx.Context().Err() != nil || ctx.CancelRequestedNow() {
		return nil, objectPullRefusal("cancelled_or_timeout")
	}
	u, err := objectPullURL(job.Payload["url"])
	if err != nil {
		return nil, err
	}
	dest := job.Payload["dest_path"]
	if dest == "." || !filepath.IsLocal(dest) || strings.ContainsAny(dest, "\\:\x00") || filepath.ToSlash(filepath.Clean(dest)) != dest {
		return nil, objectPullRefusal("invalid_dest_path")
	}
	maxBytes, err := strconv.ParseInt(job.Payload["max_bytes"], 10, 64)
	if err != nil || maxBytes < 1 || maxBytes > objectPullMaxBytes {
		return nil, objectPullRefusal("invalid_max_bytes")
	}
	var expected int64 = -1
	if raw := job.Payload["expected_size"]; raw != "" {
		expected, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || expected < 0 || expected > maxBytes {
			return nil, objectPullRefusal("invalid_expected_size")
		}
	}
	if h.WorkspaceDir == "" {
		return nil, objectPullRefusal("workspace_unavailable")
	}
	workspace, err := filepath.Abs(h.WorkspaceDir)
	if err != nil {
		return nil, objectPullRefusal("workspace_unavailable")
	}
	if denyBotProfiles(filepath.Join(workspace, filepath.FromSlash(dest))) != nil {
		return nil, objectPullRefusal("invalid_dest_path")
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, objectPullRefusal("workspace_unavailable")
	}
	defer root.Close()
	if err := objectPullEnsureParent(root, dest); err != nil {
		return nil, objectPullRefusal("invalid_dest_path")
	}
	if info, err := root.Lstat(dest); err == nil && !info.Mode().IsRegular() {
		return nil, objectPullRefusal("invalid_dest_path")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, objectPullRefusal("invalid_dest_path")
	}
	staging, err := fileFetchOpenStaging(root)
	if err != nil {
		return nil, objectPullRefusal("staging_unavailable")
	}
	defer staging.Close()
	// The unnamed staging inode is on the workspace filesystem. Check that
	// filesystem before any request; a configured size bound is an upper bound
	// on bytes we may write, even when the server omits Content-Length.
	probe := h.freeBytes
	if probe == nil {
		probe = defaultAvailableDiskBytes
	}
	available, err := probe(workspace)
	if err != nil {
		return nil, objectPullRefusal("free_space_unavailable")
	}
	margin := objectPullHeadroom(maxBytes)
	if available < uint64(maxBytes)+margin {
		return nil, objectPullRefusal("insufficient_space")
	}
	reserve := h.reserveBytes
	if reserve == nil {
		reserve = objectPullReserve
	}
	reserved, err := reserve(staging, maxBytes)
	if err != nil {
		return nil, err
	}
	if reserved {
		// Fallocate is the concurrent admission boundary. Check the remaining
		// headroom after reservation, since another writer may have raced it.
		available, err = probe(workspace)
		if err != nil {
			return nil, objectPullRefusal("free_space_unavailable")
		}
		if available < margin {
			return nil, objectPullRefusal("insufficient_space")
		}
	}

	timeout := h.transferTimeout
	if timeout <= 0 {
		timeout = objectPullTimeout(maxBytes)
	}
	deadline, cancel := context.WithTimeout(ctx.Context(), timeout)
	defer cancel()
	if ctx.CancelRequested != nil {
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-deadline.Done():
					return
				case <-ticker.C:
					if ctx.CancelRequestedNow() {
						cancel()
						return
					}
				}
			}
		}()
	}
	req, err := http.NewRequestWithContext(deadline, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, objectPullRefusal("invalid_url")
	}
	req.Header.Set("Accept-Encoding", "identity")
	assertPublic := func(ip net.IP, _ bool) error {
		if h.allowIP != nil {
			return h.allowIP(ip, false)
		}
		addr, ok := netip.AddrFromSlice(ip)
		if !ok || !coordinatorfetch.PublicIP(addr) {
			return errBlockedDestination
		}
		return wfAssertIPAllowed(ip, false)
	}
	transport := (&WebFetchHandler{allowIP: assertPublic}).guardedTransport(false)
	transport.DisableCompression = true
	transport.TLSClientConfig = h.testTLSConfig
	transport.ResponseHeaderTimeout = 30 * time.Second
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return objectPullRefusal("redirect_refused")
		}
		// net/http otherwise adds the previous full URL as Referer. Its query
		// can contain the signed delivery credential.
		r.Header.Del("Referer")
		_, err := objectPullURL(r.URL.String())
		return err
	}}
	resp, err := client.Do(req)
	if err != nil {
		var refusal *objectPullError
		if errors.As(err, &refusal) {
			return nil, refusal
		}
		return nil, objectPullRefusal("transfer_failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, objectPullRefusal("unexpected_status")
	}
	if resp.ContentLength > maxBytes {
		return nil, objectPullRefusal("size_exceeded")
	}
	if expected >= 0 && resp.ContentLength >= 0 && resp.ContentLength != expected {
		return nil, objectPullRefusal("size_mismatch")
	}
	hash := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(staging, hash), io.LimitReader(resp.Body, maxBytes+1), make([]byte, 64<<10))
	if ctx.CancelRequestedNow() || (deadline.Err() != nil && !errors.Is(deadline.Err(), context.DeadlineExceeded)) {
		return nil, objectPullRefusal("cancelled_or_timeout")
	}
	if deadline.Err() != nil {
		if n > 0 {
			return nil, objectPullRefusal("progress_timeout")
		}
		return nil, objectPullRefusal("cancelled_or_timeout")
	}
	if err != nil {
		return nil, objectPullRefusal("transfer_failed")
	}
	if n > maxBytes {
		return nil, objectPullRefusal("size_exceeded")
	}
	if expected >= 0 && n != expected {
		return nil, objectPullRefusal("size_mismatch")
	}
	// Fallocate grows the anonymous inode to maxBytes. Shrinking it to the
	// measured response both releases unused blocks and prevents zero-filled
	// reservation bytes from appearing in the published object.
	if err := staging.Truncate(n); err != nil {
		return nil, objectPullRefusal("write_failed")
	}
	if err := staging.Sync(); err != nil {
		return nil, objectPullRefusal("write_failed")
	}
	if (h.Enabled != nil && !h.Enabled()) || (h.Enabled == nil && h.Disabled) {
		return nil, objectPullRefusal("files_disabled")
	}
	if deadline.Err() != nil || ctx.CancelRequestedNow() {
		if errors.Is(deadline.Err(), context.DeadlineExceeded) && !ctx.CancelRequestedNow() {
			return nil, objectPullRefusal("progress_timeout")
		}
		return nil, objectPullRefusal("cancelled_or_timeout")
	}
	sum := hash.Sum(nil)
	if err := objectPullPublish(root, staging, dest); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, objectPullRefusal("publish_failed")
		}
		if !objectPullExistingMatches(root, dest, n, sum) {
			return nil, objectPullRefusal("destination_exists")
		}
	}
	return json.Marshal(map[string]any{"size": n, "sha256": hex.EncodeToString(sum)})
}

func (*ObjectPullHandler) Capabilities() JobCapabilities {
	return JobCapabilities{CooperativeCancel: true, Lane: LaneHeavy}
}

var _ JobHandler = (*ObjectPullHandler)(nil)

// Budget at least one MiB/s plus setup time, capped for a two-GiB object.
// A timeout after any bytes have arrived is terminal: restarting would
// redownload the entire object from byte zero.
func objectPullTimeout(maxBytes int64) time.Duration {
	seconds := (maxBytes + (1 << 20) - 1) / (1 << 20)
	return 5*time.Minute + time.Duration(seconds)*time.Second
}
