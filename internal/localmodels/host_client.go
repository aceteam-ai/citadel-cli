package localmodels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/worklock"
)

// HostEngineName is how the user's own tools label the model host.
const HostEngineName = "local-model"

// hostLockHolder is a test seam.
var hostLockHolder = func(dir string) (bool, int) {
	return worklock.IsHeldFile(filepath.Join(dir, HostLockFileName))
}

// HostPID returns the process holding the host lock, or 0. It stays set until a
// stopping host has released everything, so it is what "stopped" means.
func HostPID(dir string) int {
	held, pid := hostLockHolder(dir)
	if !held {
		return 0
	}
	return pid
}

// HostConnection is a running host and the credentials to use it.
type HostConnection struct {
	HostState
	Key string
}

// FindHost returns this user's running host, or nil when there is none. It makes
// no request. The state counts only while the process it names holds the host
// lock: after a crash another account could be listening on the recorded port,
// and must never be sent the key.
func FindHost(dir string) (*HostConnection, error) {
	pid := HostPID(dir)
	if pid == 0 {
		return nil, nil
	}
	state, err := ReadHostState(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // still starting, or stopping
	}
	if err != nil {
		return nil, fmt.Errorf("read the model host state: %w", err)
	}
	if state.PID != pid {
		return nil, nil // left by an earlier host
	}
	key, err := ReadHostKey(state.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("read the model host key: %w", err)
	}
	return &HostConnection{HostState: state, Key: key}, nil
}

// BaseURL is the host's root, without the /v1 suffix of Endpoint.
func (c *HostConnection) BaseURL() string {
	return "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(c.Port))
}

// Status, Load, Unload and Shutdown call the host's control routes.
func (c *HostConnection) Status(ctx context.Context) (HostStatus, error) {
	return c.control(ctx, http.MethodGet, "status")
}

func (c *HostConnection) Load(ctx context.Context) (HostStatus, error) {
	return c.control(ctx, http.MethodPost, "load")
}

func (c *HostConnection) Unload(ctx context.Context) (HostStatus, error) {
	return c.control(ctx, http.MethodPost, "unload")
}

func (c *HostConnection) Shutdown(ctx context.Context) (HostStatus, error) {
	return c.control(ctx, http.MethodPost, "shutdown")
}

func (c *HostConnection) control(ctx context.Context, method, action string) (HostStatus, error) {
	var status HostStatus
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	response, err := c.request(ctx, method, hostControlPrefix+action, c.ControlToken, nil)
	if err != nil {
		return status, fmt.Errorf("reach the model host: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return status, fmt.Errorf("the model host answered HTTP %d", response.StatusCode)
	}
	return status, json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&status)
}

// ChatCompletion posts an OpenAI chat request. The caller closes the body.
func (c *HostConnection) ChatCompletion(ctx context.Context, body []byte) (*http.Response, error) {
	return c.request(ctx, http.MethodPost, "/v1/chat/completions", c.Key, body)
}

func (c *HostConnection) request(ctx context.Context, method, path, token string, body []byte) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, c.BaseURL()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return client.Do(request)
}

// WaitReady loads the model if needed and returns once it answers, reporting
// each status on the way. A failed model is an error, not a retry: trying again
// is the user's choice.
func (c *HostConnection) WaitReady(ctx context.Context, report func(HostStatus)) error {
	for {
		status, err := c.Status(ctx)
		if err != nil {
			return err
		}
		if status.State == HostFailed {
			return errors.New(HostFailureText(status.Reason))
		}
		if status, err = c.Load(ctx); err != nil {
			return err
		}
		if status.State == HostReady {
			return nil
		}
		if report != nil {
			report(status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// HostFailureText is the message a person sees for a failure reason.
func HostFailureText(reason string) string {
	if reason == HostReasonOutOfMemory {
		return "Not enough memory to load this model right now. Close other GPU apps and try again, or use a smaller version."
	}
	return "The model stopped unexpectedly. Start it again, or look at the model host log for the cause."
}
