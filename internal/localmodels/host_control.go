package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/worklock"
)

// Control actions a running model host accepts on its /control routes.
const (
	HostControlStatus  = "status"
	HostControlUnload  = "unload"
	HostControlHold    = "hold"
	HostControlRelease = "release"
)

// ErrHostNotRunning means no model host has published state for this user.
var ErrHostNotRunning = errors.New("no local model host is running")

const hostControlTimeout = 30 * time.Second

// ControlHost sends one control action to this user's running model host,
// using the state file and the control key in stateDir, and returns the
// host's status afterwards. Unload and hold return once the engine has been
// stopped, so the GPU memory is free when they succeed. It talks only to
// 127.0.0.1, never through a proxy and never following a redirect.
func ControlHost(ctx context.Context, stateDir, action string) (HostStatus, error) {
	method := http.MethodPost
	switch action {
	case HostControlStatus:
		method = http.MethodGet
	case HostControlUnload, HostControlHold, HostControlRelease:
	default:
		return HostStatus{}, fmt.Errorf("unknown model host action %q", action)
	}
	state, err := ReadHostState(stateDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return HostStatus{}, ErrHostNotRunning
		}
		return HostStatus{}, err
	}
	// A crashed host can leave a state file behind. Never send a credential
	// to its former port unless the published process still owns the lock.
	if held, pid := worklock.IsHeldFileByPID(filepath.Join(stateDir, HostLockFileName)); !held || pid != state.PID {
		return HostStatus{}, ErrHostNotRunning
	}
	key, err := ReadHostKey(filepath.Join(stateDir, HostControlKeyFileName))
	if err != nil {
		return HostStatus{}, fmt.Errorf("model host control key: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, hostControlTimeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d/control/%s", state.Port, action)
	request, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return HostStatus{}, err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return HostStatus{}, fmt.Errorf("model host did not answer: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxHostStateBytes+1))
	if err != nil {
		return HostStatus{}, err
	}
	if response.StatusCode != http.StatusOK {
		return HostStatus{}, fmt.Errorf("model host refused %s (HTTP %d)", action, response.StatusCode)
	}
	if len(data) > maxHostStateBytes {
		return HostStatus{}, fmt.Errorf("model host status is too large")
	}
	var status HostStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return HostStatus{}, fmt.Errorf("invalid model host status: %w", err)
	}
	return status, nil
}
