package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/containersession"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/spf13/cobra"
)

func TestDeclaredReadRouterKeepsLifecycleHostOnlyAndIncludesContainersInInventory(t *testing.T) {
	host := &declaredScreenFixture{}
	snapshot := declaredsession.Snapshot{Sessions: []declaredsession.Declaration{{Name: "fixture"}, {Name: "container-fixture", Runtime: &declaredsession.RuntimeSpec{Kind: "container"}}}}
	metadata, screens := 0, 0
	m := &declaredReadManager{declaredLifecycle: host, config: func() (declaredsession.Snapshot, error) { return snapshot, nil }, container: func(_ context.Context, d declaredsession.Declaration, screen bool) (declaredsession.ManagedStatus, declaredsession.ScreenSnapshot, error) {
		if d.Name != "container-fixture" {
			t.Fatal("wrong container selected")
		}
		if screen {
			screens++
		} else {
			metadata++
		}
		return declaredsession.ManagedStatus{Name: d.Name, Classification: "running", InputState: "draft"}, declaredsession.ScreenSnapshot{Text: "synthetic-local-screen"}, nil
	}}
	values, err := m.Inventory(context.Background())
	if err != nil || len(values) != 2 || values[0].Name != "fixture" || values[1].Name != "container-fixture" || metadata != 1 || screens != 0 {
		t.Fatal("mixed inventory omitted a backend or requested sensitive screen")
	}
	if _, err = m.Status(context.Background(), "container-fixture"); err != nil || metadata != 2 || screens != 0 {
		t.Fatal("container status was not metadata-only")
	}
	if value, err := m.Screen(context.Background(), "container-fixture"); err != nil || value.Text == "" || screens != 1 {
		t.Fatal("explicit container screen not routed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err = m.Screen(ctx, "fixture"); err != nil || host.reads != 1 {
		t.Fatal("host screen path was changed")
	}
	for _, action := range []string{"start", "stop", "restart"} {
		switch action {
		case "start":
			_, err = m.Start(context.Background(), "container-fixture")
		case "stop":
			_, err = m.Stop(context.Background(), "container-fixture")
		case "restart":
			_, err = m.Restart(context.Background(), "container-fixture")
		}
		if err != nil || host.action != action || metadata != 2 || screens != 1 {
			t.Fatal("read router changed lifecycle admission")
		}
	}
	if _, err := m.Screen(context.Background(), "missing"); err == nil || screens != 1 {
		t.Fatal("unknown name reached a container")
	}
}

func TestDeclaredReadNativeFactoryInstallsLazyReadRouter(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires private unprivileged fixture owner")
	}
	dir := declaredCommandTempDir(t)
	manager, closeStore, err := nativeDeclaredManager(dir)
	if err != nil {
		t.Fatal("private fixture manager refused")
	}
	defer closeStore()
	router, ok := manager.(*declaredReadManager)
	if !ok || router.container == nil || router.config == nil {
		t.Fatal("native CLI factory omitted the read-only router")
	}
	// Missing config/name refuses before any runtime selector, engine, socket,
	// terminal or credential operation can be reached.
	if value, err := router.Screen(context.Background(), "fixture"); err == nil || value.Text != "" {
		t.Fatal("missing declaration reached a live backend")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("read-router construction created local state")
	}
}

func containerReadDeclaration(t *testing.T) declaredsession.Declaration {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("container declaration paths require Linux")
	}
	snapshot, err := declaredsession.DecodeConfig([]byte("sessions:\n  - name: fixture\n    harness: codex\n    command: [codex]\n    cwd: " + declaredsession.ContainerWorkRoot + "/fixture\n    runtime: {kind: container, image: '" + declaredsession.ContainerImagePrefix + "session:fixture'}\n"))
	if err != nil {
		t.Fatal("fixture config refused")
	}
	return snapshot.Sessions[0]
}

func TestContainerReadUsesOnlyInspectAndRechecksExactEngineBinding(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires private unprivileged fixture owner")
	}
	for _, screen := range []bool{false, true} {
		for _, mode := range []string{"valid", "absent", "not running", "no record", "source drift", "engine error", "changed incarnation", "changed pid", "wrong peer", "missing view", "policy deny"} {
			t.Run(fmt.Sprintf("%s/%t", mode, screen), func(t *testing.T) {
				d := containerReadDeclaration(t)
				if mode == "policy deny" {
					d.Attach.Local = "deny"
				}
				runner := &containersession.Runner{NodeDir: declaredCommandTempDir(t), RT: catalog.ContainerRuntime{EngineBin: "fixture-engine", Bin: "fixture-engine"}}
				if mode != "missing view" {
					if err := os.MkdirAll(filepath.Join(runner.ViewDir(d.Name), "sessions", d.Name), 0700); err != nil {
						t.Fatal("fixture directories unavailable")
					}
				}
				record := containersession.Record{Name: d.Name, Revision: d.Revision, Harness: d.Harness, Image: d.Runtime.Image, Volume: containersession.ContainerPrefix + d.Name + containersession.VolumeSuffix, Incarnation: strings.Repeat("a", 32)}
				calls, reads := 0, 0
				runner.Exec = func(command *exec.Cmd) ([]byte, error) {
					calls++
					if command.Process != nil || len(command.Args) != 5 || command.Args[1] != "inspect" || command.Args[2] != "--format" || strings.Contains(command.Args[3], ".Config.Env") || command.Args[4] != containersession.ContainerPrefix+d.Name {
						t.Fatal("read path attempted a non-inspect engine action")
					}
					if mode == "absent" {
						return []byte("no such container"), errors.New("fixture absence")
					}
					if mode == "engine error" {
						return []byte("private-engine-diagnostic"), errors.New("private-engine-diagnostic")
					}
					current, pid, state := record, 123, "running"
					if mode == "changed incarnation" && calls > 1 {
						current.Incarnation = strings.Repeat("b", 32)
					}
					if mode == "changed pid" && calls > 1 {
						pid++
					}
					if mode == "source drift" {
						current.Revision = "sha256:" + strings.Repeat("b", 64)
					}
					if mode == "not running" {
						state = "exited"
					}
					labels := current.Labels()
					if mode == "no record" {
						labels = nil
					}
					encoded, _ := json.Marshal(labels)
					return []byte(fmt.Sprintf("%s|0|%d|%s|%s", state, pid, current.Image, encoded)), nil
				}
				read := func(ctx context.Context, session *declaredsession.SessionStore, rendered declaredsession.Declaration, verify declaredsession.ContainerVerifier, wantScreen bool) (declaredsession.ManagedStatus, declaredsession.ScreenSnapshot, error) {
					reads++
					if session == nil || wantScreen != screen || rendered.Name != d.Name || rendered.Revision == d.Revision {
						t.Fatal("source revision was confused with rendered holder revision")
					}
					pid := 123
					if mode == "wrong peer" {
						pid++
					}
					if err := verify(ctx, d.Name, record.Incarnation, pid); err != nil {
						return declaredsession.ManagedStatus{}, declaredsession.ScreenSnapshot{Text: "partial-private-fixture"}, err
					}
					return declaredsession.ManagedStatus{Name: d.Name, Classification: "running", InputState: "draft"}, declaredsession.ScreenSnapshot{Text: "synthetic-local-screen"}, nil
				}
				status, value, err := containerSessionRead(context.Background(), runner, d, screen, read)
				valid := mode == "valid" || (mode == "policy deny" && !screen)
				if valid {
					if err != nil || reads != 1 || calls != 2 || (screen && value.Text == "") {
						t.Fatal("verified read unavailable")
					}
				} else if (mode == "absent" || mode == "not running") && !screen {
					if err != nil || status.InputState != "unknown" || reads != 0 {
						t.Fatal("nonrunning read inferred current input or woke a session")
					}
				} else if err == nil || value.Text != "" || strings.Contains(err.Error(), "private-engine-diagnostic") {
					t.Fatal("refusal returned sensitive output or lost its refusal")
				}
				if mode == "policy deny" && screen && calls != 0 {
					t.Fatal("denied screen reached engine")
				}
				if mode == "missing view" {
					if _, err := os.Stat(runner.ViewDir(d.Name)); !os.IsNotExist(err) {
						t.Fatal("read created a missing holder view")
					}
				}
				if runner.Creds != nil || runner.IsTmpfs != nil || runner.ClearStop != nil || runner.WaitReady != nil {
					t.Fatal("read-only runner acquired mutation or credential dependencies")
				}
			})
		}
	}
}

func TestDeclaredContainerReadCLIUsesLocalStartupAndExplicitSelection(t *testing.T) {
	for _, action := range []string{"status", "screen", "list"} {
		d := containerReadDeclaration(t)
		dir := declaredCommandTempDir(t)
		rootCalls, reads, closes := 0, 0, 0
		manager := &declaredReadManager{declaredLifecycle: &declaredFakeLifecycle{}, config: func() (declaredsession.Snapshot, error) {
			return declaredsession.Snapshot{Sessions: []declaredsession.Declaration{d}}, nil
		}, container: func(_ context.Context, got declaredsession.Declaration, screen bool) (declaredsession.ManagedStatus, declaredsession.ScreenSnapshot, error) {
			reads++
			if got.Name != d.Name || screen != (action == "screen") {
				t.Fatal("wrong container read routed")
			}
			return declaredsession.ManagedStatus{Name: d.Name, Classification: "running", InputState: "unknown"}, declaredsession.ScreenSnapshot{Text: "synthetic-local-screen"}, nil
		}}
		root := &cobra.Command{Use: "fixture", PersistentPreRun: func(*cobra.Command, []string) { rootCalls++ }}
		root.AddCommand(newDeclaredSessionsCommand(func(selected string) (declaredLifecycle, func() error, error) {
			if selected != dir {
				t.Fatal("container read changed selected root")
			}
			return manager, func() error { closes++; return nil }, nil
		}))
		var output bytes.Buffer
		root.SetOut(&output)
		root.SetErr(new(bytes.Buffer))
		args := []string{"sessions", "--node-config-dir", dir, action}
		if action != "list" {
			args = append(args, d.Name)
		}
		root.SetArgs(args)
		if err := root.Execute(); err != nil || rootCalls != 0 || reads != 1 || closes != 1 || !json.Valid(output.Bytes()) {
			t.Fatal("container read bypassed local CLI isolation or leaked its store")
		}
		if action != "screen" && bytes.Contains(output.Bytes(), []byte("synthetic-local-screen")) {
			t.Fatal("container metadata output exposed screen")
		}
	}
}
