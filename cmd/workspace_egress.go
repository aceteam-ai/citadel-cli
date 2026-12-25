package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/workspaceproxy"
	"gopkg.in/yaml.v3"
)

const (
	workspaceEgressLabel  = "aceteam.workspace.egress"
	workspaceProxyService = "workspace-proxy"
	workspaceProxyURL     = "http://127.0.0.1:3128"
	workspaceRunDirName   = "workspace-run"
)

// workspaceEgress owns the node side of a public workspace's network: the one
// guard that decides and dials every outbound connection. The guard lives in
// the worker process, so only the worker may start a public workspace. A node
// has one workspace module, so there is at most one guard.
type workspaceEgress struct {
	runDir     func() string
	binary     func() (string, error)
	startGuard func(runParent string) (*workspaceproxy.NodeGuard, error)
	log        func(format string, args ...any)
	// canaryWait bounds the time from a finished compose up to the helper's
	// canary reaching the guard.
	canaryWait time.Duration

	mu    sync.Mutex
	owner context.Context // nil until the worker enables it
	guard *workspaceproxy.NodeGuard
	ready bool // the canary passed and traffic was released
	stop  chan struct{}
}

func newWorkspaceEgress() *workspaceEgress {
	return &workspaceEgress{
		runDir:     func() string { return filepath.Join(network.GetNodeConfigDir(), workspaceRunDirName) },
		binary:     workspaceHelperBinary,
		startGuard: workspaceproxy.StartNodeGuard,
		log:        Log,
		canaryWait: 60 * time.Second,
	}
}

var nodeWorkspaceEgress = newWorkspaceEgress()

func workspaceHelperBinary() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// enable makes this process the guard owner until ctx ends. The caller must
// hold the single-instance worker lock: a second owner would sweep the first
// one's socket directory.
func (e *workspaceEgress) enable(ctx context.Context) {
	e.mu.Lock()
	e.owner = ctx
	e.mu.Unlock()
	context.AfterFunc(ctx, e.close)
}

// owned reports whether this process is the guard owner.
func (e *workspaceEgress) owned() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.owner != nil && e.owner.Err() == nil
}

// live reports whether a workspace has a released guard.
func (e *workspaceEgress) live() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.guard != nil && e.ready
}

// close ends every tunnel and removes the socket. The workspace then has no
// route out, whether or not its containers are still running.
func (e *workspaceEgress) close() { e.closeGuard(nil) }

// closeGuard closes the current guard, or only the given one when it is set.
func (e *workspaceEgress) closeGuard(only *workspaceproxy.NodeGuard) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.guard == nil || (only != nil && e.guard != only) {
		return
	}
	close(e.stop)
	e.guard.Close()
	e.guard, e.stop, e.ready = nil, nil, false
}

// begin prepares the installed compose file for one start. It returns the
// function the caller must run with the compose up result: that waits for the
// helper's canary, then releases traffic. On any failure the guard is closed
// and down stops the workspace, so a start never leaves a half-routed one.
func (e *workspaceEgress) begin(composePath string, rt catalog.ContainerRuntime, down func() error) (func(error) error, error) {
	installed, err := os.ReadFile(composePath)
	if err != nil {
		return nil, fmt.Errorf("read workspace compose: %w", err)
	}
	if !workspaceIsPublic(installed) {
		e.close()
		return func(err error) error { return err }, nil
	}
	if runtime.GOOS != "linux" {
		return nil, errors.New("a workspace with public egress requires Linux")
	}
	if !e.owned() {
		return nil, errors.New("a workspace with public egress can only be started by the running worker (citadel work)")
	}
	binary, err := e.binary()
	if err != nil {
		return nil, fmt.Errorf("locate workspace helper binary: %w", err)
	}
	e.close()
	runDir := e.runDir()
	if err := prepareWorkspaceRunDir(runDir); err != nil {
		return nil, err
	}
	guard, err := e.startGuard(runDir)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.owner.Err() != nil {
		e.mu.Unlock()
		guard.Close()
		return nil, errors.New("worker is shutting down")
	}
	owner, stop := e.owner, make(chan struct{})
	e.guard, e.stop = guard, stop
	e.mu.Unlock()
	go e.watch(guard, stop)

	data, err := workspaceComposeWithHelper(installed, rt, workspaceProxyMount{
		directory: guard.Directory(), binary: binary, canaryURL: guard.CanaryURL(),
	})
	if err == nil {
		err = replaceWorkspaceCompose(composePath, data)
	}
	if err != nil {
		e.closeGuard(guard)
		return nil, err
	}
	return func(upErr error) error {
		err := upErr
		if err == nil {
			err = e.release(owner, guard, stop)
		}
		if err == nil {
			return nil
		}
		e.closeGuard(guard)
		if downErr := down(); downErr != nil {
			err = fmt.Errorf("%w (stopping the workspace also failed: %v)", err, downErr)
		}
		return err
	}, nil
}

// release waits for the canary and then lets traffic through.
func (e *workspaceEgress) release(owner context.Context, guard *workspaceproxy.NodeGuard, stop <-chan struct{}) error {
	deadline := time.NewTimer(e.canaryWait)
	defer deadline.Stop()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for !guard.CanarySeen() {
		select {
		case <-owner.Done():
			return errors.New("worker is shutting down")
		case <-stop:
			return errors.New("workspace egress guard stopped before the workspace was ready")
		case <-deadline.C:
			return errors.New("workspace egress helper did not reach the node guard")
		case <-poll.C:
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.guard != guard {
		return errors.New("workspace egress guard stopped before the workspace was ready")
	}
	if err := guard.ReleaseAfterCanary(); err != nil {
		return err
	}
	e.ready = true
	return nil
}

// watch closes a guard whose server died, which also drops its open tunnels.
// The next reconcile pass sees no live guard and starts the workspace again.
func (e *workspaceEgress) watch(guard *workspaceproxy.NodeGuard, stop <-chan struct{}) {
	select {
	case <-stop:
	case <-guard.Failed():
		e.log("workspace egress guard stopped unexpectedly; the workspace has no network until it is restarted")
		e.closeGuard(guard)
	}
}

// prepareWorkspaceRunDir makes the owner-only parent of the guard's socket
// directory and removes what a crashed worker left in it.
func prepareWorkspaceRunDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create workspace run directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("workspace run directory is not a directory")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "workspace-") {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func replaceWorkspaceCompose(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("write workspace compose: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write workspace compose: %w", err)
	}
	return nil
}

func workspaceIsPublic(compose []byte) bool {
	var doc struct {
		Services map[string]struct {
			Labels map[string]string `yaml:"labels"`
		} `yaml:"services"`
	}
	return yaml.Unmarshal(compose, &doc) == nil &&
		doc.Services[workspaceModuleName].Labels[workspaceEgressLabel] == "public"
}

// workspaceProxyMount holds host paths that only the node's own guard supplies.
type workspaceProxyMount struct {
	directory string
	binary    string
	canaryURL string
}

// workspaceComposeWithHelper adds, or replaces, the transport helper in an
// installed public workspace. The workload keeps no network of its own.
func workspaceComposeWithHelper(installed []byte, rt catalog.ContainerRuntime, proxy workspaceProxyMount) ([]byte, error) {
	if !filepath.IsAbs(proxy.directory) || !filepath.IsAbs(proxy.binary) || proxy.canaryURL == "" {
		return nil, errors.New("workspace egress requires a node-owned guard")
	}
	var doc map[string]any
	if err := yaml.Unmarshal(installed, &doc); err != nil {
		return nil, fmt.Errorf("parse workspace compose: %w", err)
	}
	services, _ := doc["services"].(map[string]any)
	workspace, _ := services[workspaceModuleName].(map[string]any)
	image, _ := workspace["image"].(string)
	if !workspaceIsPublic(installed) || workspace["network_mode"] != "none" || !workspaceImagePattern.MatchString(image) {
		return nil, errors.New("installed workspace compose is not a networkless public workspace")
	}
	bind := func(source, target string) map[string]any {
		return map[string]any{"type": "bind", "source": source, "target": target, "read_only": true}
	}
	helper := map[string]any{
		"image": image, "network_mode": "service:" + workspaceModuleName,
		"depends_on": []string{workspaceModuleName},
		"entrypoint": []string{"/run/citadel", "workspace-proxy-shim", "/run/workspace/egress.sock", proxy.canaryURL},
		"user":       fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"volumes":    []any{bind(proxy.directory, "/run/workspace"), bind(proxy.binary, "/run/citadel")},
		"cap_drop":   []string{"ALL"}, "security_opt": []string{"no-new-privileges:true"},
		"read_only": true, "pids_limit": 128, "mem_limit": "256m", "cpus": "1",
	}
	if rt.IsPodman() {
		helper["userns_mode"] = "keep-id"
	}
	services[workspaceProxyService] = helper
	return yaml.Marshal(doc)
}
