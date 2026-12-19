package cmd

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/containersession"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

// Only reads are routed here. Host lifecycle methods remain the original
// manager's methods, which refuse container start/stop/restart. No read wakes,
// reseals, materializes credentials or installs anything.
type declaredReadManager struct {
	declaredLifecycle
	config    func() (declaredsession.Snapshot, error)
	container func(context.Context, declaredsession.Declaration, bool) (declaredsession.ManagedStatus, declaredsession.ScreenSnapshot, error)
}

func (m *declaredReadManager) declaration(name string) (declaredsession.Declaration, error) {
	if declaredsession.ValidateName(name) != nil {
		return declaredsession.Declaration{}, declaredsession.ErrConfig
	}
	snapshot, err := m.config()
	if err != nil {
		return declaredsession.Declaration{}, err
	}
	d, found := snapshot.Lookup(name)
	if !found {
		return declaredsession.Declaration{}, declaredsession.ErrConfig
	}
	return d, nil
}

func (m *declaredReadManager) Status(ctx context.Context, name string) (declaredsession.ManagedStatus, error) {
	d, err := m.declaration(name)
	if err != nil {
		return declaredsession.ManagedStatus{Name: name, Classification: "config_error", InputState: "unknown"}, err
	}
	if !d.IsContainer() {
		return m.declaredLifecycle.Status(ctx, name)
	}
	status, _, err := m.container(ctx, d, false)
	return status, err
}

func (m *declaredReadManager) Inventory(ctx context.Context) ([]declaredsession.ManagedStatus, error) {
	snapshot, err := m.config()
	if err != nil {
		return nil, err
	}
	result := make([]declaredsession.ManagedStatus, 0, len(snapshot.Sessions))
	var failures []error
	for _, d := range snapshot.Sessions {
		var status declaredsession.ManagedStatus
		if d.IsContainer() {
			status, _, err = m.container(ctx, d, false)
		} else {
			status, err = m.declaredLifecycle.Status(ctx, d.Name)
		}
		result = append(result, status)
		if err != nil {
			failures = append(failures, err)
		}
	}
	return result, errors.Join(failures...)
}

func (m *declaredReadManager) Screen(ctx context.Context, name string) (declaredsession.ScreenSnapshot, error) {
	d, err := m.declaration(name)
	if err != nil {
		return declaredsession.ScreenSnapshot{}, err
	}
	if d.IsContainer() {
		_, value, err := m.container(ctx, d, true)
		return value, err
	}
	reader, ok := m.declaredLifecycle.(interface {
		Screen(context.Context, string) (declaredsession.ScreenSnapshot, error)
	})
	if !ok {
		return declaredsession.ScreenSnapshot{}, declaredsession.ErrUnavailable
	}
	return reader.Screen(ctx, name)
}

type containerHolderRead func(context.Context, *declaredsession.SessionStore, declaredsession.Declaration, declaredsession.ContainerVerifier, bool) (declaredsession.ManagedStatus, declaredsession.ScreenSnapshot, error)

func nativeContainerSessionRead(ctx context.Context, nodeDir string, d declaredsession.Declaration, screen bool) (declaredsession.ManagedStatus, declaredsession.ScreenSnapshot, error) {
	if !d.IsContainer() || declaredsession.ValidateDeclaration(d) != nil || (screen && d.Attach.Local != "interactive" && d.Attach.Local != "readonly") {
		return declaredsession.ManagedStatus{Name: d.Name, Classification: "config_error", InputState: "unknown"}, declaredsession.ScreenSnapshot{}, declaredsession.ErrConfig
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	runtime, err := catalog.SelectContainerRuntimeContext(ctx)
	if err != nil {
		return declaredsession.ManagedStatus{Name: d.Name, Classification: "isolation_unavailable", InputState: "unknown"}, declaredsession.ScreenSnapshot{}, declaredsession.ErrUnavailable
	}
	// A read-only runner deliberately has no credential store, tmpfs resolver,
	// launcher, ready wait or logging callback. Only Observe is used below.
	runner := &containersession.Runner{RT: runtime, NodeDir: nodeDir, Exec: func(command *exec.Cmd) ([]byte, error) {
		command.WaitDelay = time.Second
		return command.CombinedOutput()
	}}
	return containerSessionRead(ctx, runner, d, screen, func(ctx context.Context, session *declaredsession.SessionStore, rendered declaredsession.Declaration, verify declaredsession.ContainerVerifier, screen bool) (declaredsession.ManagedStatus, declaredsession.ScreenSnapshot, error) {
		if screen {
			value, err := declaredsession.ReadContainerScreen(ctx, session, rendered, Version, verify)
			return declaredsession.ManagedStatus{}, value, err
		}
		status, err := declaredsession.ReadContainerStatus(ctx, session, rendered, Version, verify)
		return status, declaredsession.ScreenSnapshot{}, err
	})
}

func containerReadMatches(d declaredsession.Declaration, observed containersession.Observed) bool {
	return d.IsContainer() && observed.Exists && observed.HasRecord && observed.State == "running" && observed.Pid > 0 && observed.Record.Name == d.Name && observed.Record.Volume == containersession.ContainerPrefix+d.Name+containersession.VolumeSuffix && observed.Record.Revision == d.Revision && observed.Record.Harness == d.Harness && observed.Record.Image == d.Runtime.Image && len(observed.Record.Incarnation) == 32 && strings.Trim(observed.Record.Incarnation, "0123456789abcdef") == ""
}

func containerSessionRead(ctx context.Context, runner *containersession.Runner, d declaredsession.Declaration, screen bool, read containerHolderRead) (declaredsession.ManagedStatus, declaredsession.ScreenSnapshot, error) {
	status := declaredsession.ManagedStatus{Name: d.Name, Classification: "holder_lost", InputState: "unknown"}
	refuse := func() (declaredsession.ManagedStatus, declaredsession.ScreenSnapshot, error) {
		return status, declaredsession.ScreenSnapshot{}, declaredsession.ErrUnavailable
	}
	if runner == nil || read == nil || !d.IsContainer() || declaredsession.ValidateDeclaration(d) != nil {
		return refuse()
	}
	if screen && d.Attach.Local != "interactive" && d.Attach.Local != "readonly" {
		return refuse()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	observed, err := runner.Observe(ctx, d.Name)
	if err != nil {
		return refuse()
	} // Never return raw engine diagnostics.
	if !observed.Exists {
		status.Classification = "not_started"
		if screen {
			return refuse()
		}
		return status, declaredsession.ScreenSnapshot{}, nil
	}
	if !observed.HasRecord {
		return refuse()
	}
	if observed.Record.Revision != d.Revision || observed.Record.Image != d.Runtime.Image || observed.Record.Harness != d.Harness {
		status.Classification = "config_drift"
		return refuse()
	}
	if observed.State != "running" {
		status.Classification = "not_running"
		if screen {
			return refuse()
		}
		return status, declaredsession.ScreenSnapshot{}, nil
	}
	if !containerReadMatches(d, observed) {
		return refuse()
	}
	raw, err := containersession.RenderConfig(d)
	if err != nil {
		return refuse()
	}
	configuration, err := declaredsession.DecodeConfig(raw)
	if err != nil {
		return refuse()
	}
	rendered, ok := configuration.Lookup(d.Name)
	if !ok {
		return refuse()
	}
	store, err := declaredsession.OpenStore(runner.ViewDir(d.Name))
	if err != nil {
		return refuse()
	}
	defer store.Close()
	session, err := store.OpenSession(d.Name, false)
	if err != nil {
		return refuse()
	}
	defer session.Close()
	verify := func(ctx context.Context, name, incarnation string, peerPID int) error {
		current, err := runner.Observe(ctx, d.Name)
		if err != nil || name != d.Name || incarnation != observed.Record.Incarnation || !containerReadMatches(d, current) || current.Record != observed.Record || current.Pid != observed.Pid || peerPID != current.Pid {
			return declaredsession.ErrPeer
		}
		return nil
	}
	value, snapshot, err := read(ctx, session, rendered, verify, screen)
	if err != nil {
		return refuse()
	}
	return value, snapshot, nil
}
