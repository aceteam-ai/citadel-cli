package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/apps"
)

type appTestRunner struct {
	run func(string, ...string) (string, error)
}

func (r appTestRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	return r.run(name, args...)
}

func TestAppNativeHostNetworkRequiresExplicitOptIn(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	if err := requireNativeWebUIOptIn(true, false, false); err == nil || !strings.Contains(err.Error(), "--host-network") || !strings.Contains(err.Error(), "citadel-managed Ollama") {
		t.Fatalf("missing native opt-in refusal: %v", err)
	}
	if err := requireNativeWebUIOptIn(true, true, false); err != nil {
		t.Fatal(err)
	}
	if err := requireNativeWebUIOptIn(true, false, true); err != nil {
		t.Fatal(err)
	}
	if err := requireNativeWebUIOptIn(false, false, false); err != nil {
		t.Fatal(err)
	}
}

func TestAppNativeOptInCommandRefusals(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native host networking is Linux-only")
	}
	useCmdFixtureHome(t, t.TempDir())
	oldRunner, oldNative, oldOptIn := appCommandRunner, appNativeOllama, appHostNetwork
	t.Cleanup(func() { appCommandRunner, appNativeOllama, appHostNetwork = oldRunner, oldNative, oldOptIn })
	appCommandRunner = func() apps.CommandRunner {
		return appTestRunner{run: func(name string, args ...string) (string, error) {
			if name == "docker" && len(args) == 1 && args[0] == "info" {
				return "", nil
			}
			t.Fatalf("unexpected container command: %s %v", name, args)
			return "", nil
		}}
	}
	appNativeOllama = func() bool { return true }
	appHostNetwork = false
	refusal := requireNativeWebUIOptIn(true, false, false).Error()
	if err := runAppInstall(appInstallCmd, []string{"ollama-webui"}); err == nil || err.Error() != refusal {
		t.Fatalf("fresh install refusal = %v", err)
	}
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state.Set(apps.InstalledApp{Name: "ollama-webui", Image: "fixture-image", ContainerID: strings.Repeat("a", 12), HostPort: 8103})
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	if err := runAppInstall(appInstallCmd, []string{"ollama-webui"}); err == nil || err.Error() != refusal {
		t.Fatalf("existing install refusal = %v", err)
	}
	if err := runAppStart(appStartCmd, []string{"ollama-webui"}); err == nil || err.Error() != refusal {
		t.Fatalf("start refusal = %v", err)
	}
}

func TestAppHostNetworkOptInFailedSaveRestoresState(t *testing.T) {
	home := t.TempDir()
	useCmdFixtureHome(t, home)
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	previous := apps.InstalledApp{Name: "ollama-webui", HostPort: 8103}
	state.Set(previous)
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, ".citadel", "apps", "state.json.tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveHostNetworkOptIn(state, previous); err == nil {
		t.Fatal("blocked state save accepted")
	}
	if got, _ := state.Get("ollama-webui"); got.HostNetwork {
		t.Fatal("in-memory opt-in was not restored")
	}
	reloaded, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := reloaded.Get("ollama-webui"); got.HostNetwork {
		t.Fatal("failed save persisted the opt-in")
	}
}

func TestAppFailedMigrationRecordsStatusError(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state.Set(apps.InstalledApp{Name: "ollama-webui", Image: "fixture-image", ContainerID: strings.Repeat("a", 12), HostPort: 8103, HostNetwork: true})
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	runner := appTestRunner{run: func(name string, args ...string) (string, error) {
		if name != "docker" || len(args) < 1 || args[0] != "inspect" {
			t.Fatalf("unexpected command: %s %v", name, args)
		}
		return "", errors.New("fixture container absent")
	}}
	if err := reconcileWebUIWithStatus(context.Background(), runner, state, true); err == nil {
		t.Fatal("missing container accepted")
	}
	reloaded, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := reloaded.Get("ollama-webui")
	if !got.HostNetwork || !strings.Contains(got.NetworkError, "does not match managed state") {
		t.Fatalf("missing persisted migration error: %+v", got)
	}
}

func TestAppStatusSaveKeepsMigrationBaselineCurrent(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state.Set(apps.InstalledApp{Name: "ollama-webui", ContainerID: "old", NetworkError: "old status"})
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	// Native reconciliation skips a record without host-network opt-in, but
	// clearing its old status still saves through a separate state snapshot.
	if err := reconcileWebUIWithStatus(context.Background(), appTestRunner{run: func(string, ...string) (string, error) {
		t.Fatal("no container command expected")
		return "", nil
	}}, state, true); err != nil {
		t.Fatal(err)
	}
	updated, _ := state.Get("ollama-webui")
	if updated.NetworkError != "" {
		t.Fatalf("stale status in caller: %+v", updated)
	}
	updated.ContainerID = "replacement"
	state.Set(updated)
	if err := state.Save(); err != nil {
		t.Fatalf("later migration save conflicts with its own status update: %v", err)
	}
	saved, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := saved.Get("ollama-webui"); got.ContainerID != "replacement" || got.NetworkError != "" {
		t.Fatalf("migration update was not saved: %+v", got)
	}
}

func TestAppStatusShowsPendingNativeOptIn(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native host networking is Linux-only")
	}
	useCmdFixtureHome(t, t.TempDir())
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state.Set(apps.InstalledApp{Name: "ollama-webui", Image: "fixture-image", ContainerID: strings.Repeat("a", 12), HostPort: 8103, HostNetwork: true, NetworkError: "migration requires manual review"})
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	oldRunner, oldNative, oldStdout := appCommandRunner, appNativeOllama, os.Stdout
	appCommandRunner = func() apps.CommandRunner {
		return appTestRunner{run: func(string, ...string) (string, error) { return "", errors.New("fixture inspect unavailable") }}
	}
	appNativeOllama = func() bool { return true }
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = write
	t.Cleanup(func() {
		os.Stdout = oldStdout
		appCommandRunner, appNativeOllama = oldRunner, oldNative
		_ = read.Close()
		_ = write.Close()
	})
	if err := runAppStatus(appStatusCmd, nil); err != nil {
		t.Fatal(err)
	}
	_ = write.Close()
	output, err := io.ReadAll(read)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), "opt-in recorded, not yet migrated") || !strings.Contains(string(output), "migration requires manual review") {
		t.Fatalf("pending opt-in status missing: %s", output)
	}
}

func TestAppFreshHostNetworkInstallRecordsBeforeRun(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native host networking is Linux-only")
	}
	useCmdFixtureHome(t, t.TempDir())
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	manifest := apps.OllamaWebUIManifest(true)
	dataDir := t.TempDir()
	interrupted := errors.New("interrupted after record")
	runner := appTestRunner{run: func(name string, args ...string) (string, error) {
		if name != "docker" || len(args) == 0 || args[0] != "run" {
			t.Fatalf("unexpected interruption point: %s %v", name, args)
		}
		reloaded, err := apps.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		got, ok := reloaded.Get("ollama-webui")
		if !ok || !got.HostNetwork || got.HostPort != 8103 || got.ContainerID != "" {
			t.Fatalf("pending record missing before %s: %+v", name, got)
		}
		panic(interrupted)
	}}
	func() {
		defer func() {
			if recover() != interrupted {
				t.Fatal("install did not reach interruption point")
			}
		}()
		_ = installAppWithRecord(context.Background(), runner, state, manifest, 8103, dataDir, true)
	}()
	reloaded, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloaded.Get("ollama-webui"); !ok || !got.HostNetwork || got.HostPort != 8103 {
		t.Fatalf("pending record lost after interruption: %+v", got)
	}
}

func TestAppFailedInstallRemovesPendingRecord(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	manifest := apps.OllamaWebUIManifest(true)
	runner := appTestRunner{run: func(_ string, args ...string) (string, error) {
		if args[0] == "inspect" {
			return "Error: No such object: citadel-app-ollama-webui", errors.New("fixture absent")
		}
		return "", errors.New("fixture run failure")
	}}
	if err := installAppWithRecord(context.Background(), runner, state, manifest, 8103, t.TempDir(), true); err == nil {
		t.Fatal("failed container start accepted")
	}
	reloaded, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.Get("ollama-webui"); ok {
		t.Fatal("failed install retained pending record")
	}
}

func TestAppLaunchErrorKeepsCreatedContainerRecoverable(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	useCmdFixtureHome(t, t.TempDir())
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	runner := appTestRunner{run: func(_ string, args ...string) (string, error) {
		switch args[0] {
		case "run":
			return "", errors.New("synthetic launch interruption")
		case "inspect":
			return "running", nil
		default:
			t.Fatalf("unexpected command: %v", args)
			return "", nil
		}
	}}
	err = installAppWithRecord(context.Background(), runner, state, apps.OllamaWebUIManifest(true), 8103, t.TempDir(), true)
	if err == nil || !strings.Contains(err.Error(), "pending app state remains") {
		t.Fatalf("launch error lost recovery path: %v", err)
	}
	reloaded, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloaded.Get("ollama-webui"); !ok || got.ContainerID != "" {
		t.Fatalf("pending record missing: %+v", got)
	}
}

func TestAppFinalSaveFailureReportsCleanup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	home := t.TempDir()
	useCmdFixtureHome(t, home)
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	tmpPath := filepath.Join(home, ".citadel", "apps", "state.json.tmp")
	removed := false
	runner := appTestRunner{run: func(_ string, args ...string) (string, error) {
		switch args[0] {
		case "run":
			if err := os.Mkdir(tmpPath, 0700); err != nil {
				t.Fatal(err)
			}
			return strings.Repeat("a", 64), nil
		case "rm":
			removed = true
			return "", nil
		default:
			t.Fatalf("unexpected command: %v", args)
			return "", nil
		}
	}}
	err = installAppWithRecord(context.Background(), runner, state, apps.OllamaWebUIManifest(true), 8103, t.TempDir(), true)
	if err == nil || !strings.Contains(err.Error(), "pending record remains") || !removed {
		t.Fatalf("final-save cleanup = %v, removed=%v", err, removed)
	}
	reloaded, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloaded.Get("ollama-webui"); !ok || got.ContainerID != "" {
		t.Fatalf("pending record not preserved: %+v", got)
	}
}

func TestAppFinalSaveFailureReportsFailedRemoval(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	home := t.TempDir()
	useCmdFixtureHome(t, home)
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	tmpPath := filepath.Join(home, ".citadel", "apps", "state.json.tmp")
	runner := appTestRunner{run: func(_ string, args ...string) (string, error) {
		switch args[0] {
		case "run":
			if err := os.Mkdir(tmpPath, 0700); err != nil {
				t.Fatal(err)
			}
			return strings.Repeat("a", 64), nil
		case "rm":
			return "", errors.New("synthetic removal failure")
		default:
			t.Fatalf("unexpected command: %v", args)
			return "", nil
		}
	}}
	err = installAppWithRecord(context.Background(), runner, state, apps.OllamaWebUIManifest(true), 8103, t.TempDir(), true)
	if err == nil || !strings.Contains(err.Error(), "container removal failed") || !strings.Contains(err.Error(), "pending record remains") {
		t.Fatalf("failed removal reported incorrectly: %v", err)
	}
	reloaded, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloaded.Get("ollama-webui"); !ok || got.ContainerID != "" {
		t.Fatalf("pending record not preserved: %+v", got)
	}
}

func TestAppFinalSaveFailureWithoutHostNetwork(t *testing.T) {
	for _, removeFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("remove_fails=%t", removeFails), func(t *testing.T) {
			home := t.TempDir()
			useCmdFixtureHome(t, home)
			state, err := apps.LoadState()
			if err != nil {
				t.Fatal(err)
			}
			tmpPath := filepath.Join(home, ".citadel", "apps", "state.json.tmp")
			removed := false
			runner := appTestRunner{run: func(_ string, args ...string) (string, error) {
				switch args[0] {
				case "run":
					if err := os.MkdirAll(tmpPath, 0700); err != nil {
						t.Fatal(err)
					}
					return strings.Repeat("a", 64), nil
				case "rm":
					if removeFails {
						return "", errors.New("synthetic removal failure")
					}
					removed = true
					return "", nil
				default:
					t.Fatalf("unexpected command: %v", args)
					return "", nil
				}
			}}
			manifest, _ := apps.Lookup("jupyter")
			err = installAppWithRecord(context.Background(), runner, state, manifest, 8104, t.TempDir(), false)
			if err == nil || strings.Contains(err.Error(), "pending") {
				t.Fatalf("non-host final-save error mentions a pending record: %v", err)
			}
			if removeFails {
				if !strings.Contains(err.Error(), "not recorded in app state") || !strings.Contains(err.Error(), "docker rm -f citadel-app-jupyter") ||
					!strings.Contains(err.Error(), "app data is kept") {
					t.Fatalf("leftover container not identified: %v", err)
				}
			} else if !removed || !strings.Contains(err.Error(), "new container was removed") {
				t.Fatalf("cleanup not reported: %v, removed=%v", err, removed)
			}
			if _, ok := state.Get("jupyter"); ok {
				t.Fatal("in-memory state kept an unsaved record")
			}
		})
	}
}

func TestAppInstallNameConflictGuidesInspection(t *testing.T) {
	for _, hostNetwork := range []bool{false, true} {
		t.Run(fmt.Sprintf("host_network=%t", hostNetwork), func(t *testing.T) {
			if hostNetwork && runtime.GOOS != "linux" {
				t.Skip("host networking is Linux-only")
			}
			useCmdFixtureHome(t, t.TempDir())
			state, err := apps.LoadState()
			if err != nil {
				t.Fatal(err)
			}
			manifest, _ := apps.Lookup("jupyter")
			if hostNetwork {
				manifest = apps.OllamaWebUIManifest(true)
			}
			container := apps.ContainerName(manifest.Name)
			runner := appTestRunner{run: func(_ string, args ...string) (string, error) {
				if args[0] != "run" {
					t.Fatalf("conflict handling ran %v; it must not touch the existing container", args)
				}
				return `docker: Error response from daemon: Conflict. The container name "/` + container + `" is already in use by container "abc".`, errors.New("exit status 125")
			}}
			err = installAppWithRecord(context.Background(), runner, state, manifest, 8103, t.TempDir(), hostNetwork)
			if err == nil || !strings.Contains(err.Error(), "docker inspect "+container) || !strings.Contains(err.Error(), "app data is kept") {
				t.Fatalf("conflict guidance missing: %v", err)
			}
			reloaded, err := apps.LoadState()
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := reloaded.Get(manifest.Name); ok {
				t.Fatalf("pending record kept for a container this install did not create: %+v", got)
			}
		})
	}
}

func TestAppFreshHostNetworkInstallBindsAttemptLabel(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	useCmdFixtureHome(t, t.TempDir())
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	var runArgs string
	runner := appTestRunner{run: func(_ string, args ...string) (string, error) {
		runArgs = strings.Join(args, " ")
		return strings.Repeat("a", 64), nil
	}}
	if err := installAppWithRecord(context.Background(), runner, state, apps.OllamaWebUIManifest(true), 8103, t.TempDir(), true); err != nil {
		t.Fatal(err)
	}
	reloaded, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := reloaded.Get("ollama-webui")
	if got.PendingAttempt == "" || got.PendingAttempt == "1" || !strings.Contains(runArgs, "ai.aceteam.citadel.webui-pending="+got.PendingAttempt) {
		t.Fatalf("attempt not bound: %+v, run %q", got, runArgs)
	}
}

func TestAppStartupRecoveryRechecksOllamaMode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	useCmdFixtureHome(t, t.TempDir())
	state, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state.Set(apps.InstalledApp{Name: "ollama-webui", Image: apps.OllamaWebUIManifest(true).Image, HostPort: 8103, HostNetwork: true})
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	oldRunner, oldNative := appCommandRunner, appNativeOllama
	t.Cleanup(func() { appCommandRunner, appNativeOllama = oldRunner, oldNative })
	appCommandRunner = func() apps.CommandRunner {
		return appTestRunner{run: func(name string, args ...string) (string, error) {
			t.Fatalf("recovery ran %s %v after Ollama left native mode", name, args)
			return "", nil
		}}
	}
	appNativeOllama = func() bool { return false }
	reconcileInstalledWebUI(context.Background())
	reloaded, err := apps.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := reloaded.Get("ollama-webui"); got.ContainerID != "" {
		t.Fatalf("pending install resumed: %+v", got)
	}
}

func TestAppPendingRecoveryCommands(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	for _, command := range []string{"install", "start", "startup", "uninstall"} {
		for _, interruptedAfterRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/after_run=%t", command, interruptedAfterRun), func(t *testing.T) {
				useCmdFixtureHome(t, t.TempDir())
				state, err := apps.LoadState()
				if err != nil {
					t.Fatal(err)
				}
				manifest := apps.OllamaWebUIManifest(true)
				state.Set(apps.InstalledApp{Name: "ollama-webui", Image: manifest.Image, HostPort: 8103, HostNetwork: true})
				if err := state.Save(); err != nil {
					t.Fatal(err)
				}
				dataDir, _ := apps.AppDataDir("ollama-webui")
				id := strings.Repeat("b", 64)
				containerExists := interruptedAfterRun
				inspect := fmt.Sprintf(`{"Id":%q,"Config":{"Image":%q,"Env":["OLLAMA_BASE_URL=http://127.0.0.1:11434","HOST=127.0.0.1","PORT=8103"],"Labels":{"ai.aceteam.citadel.webui-pending":"1"}},"State":{"Running":true},"HostConfig":{"NetworkMode":"host","RestartPolicy":{"Name":"unless-stopped"}},"Mounts":[{"Source":%q,"Destination":"/app/backend/data"}]}`, id, manifest.Image, dataDir+"/data")
				runner := appTestRunner{run: func(_ string, args ...string) (string, error) {
					switch args[0] {
					case "info":
						return "", nil
					case "image":
						return "sha256:" + id, nil
					case "inspect":
						if args[len(args)-1] == "citadel-app-ollama-webui-migration-backup" || !containerExists {
							return "Error: No such object: " + args[len(args)-1], errors.New("exit status 1")
						}
						if len(args) >= 3 && args[2] == "{{.State.Status}}" {
							return "running", nil
						}
						return inspect, nil
					case "run":
						containerExists = true
						return id, nil
					case "rm":
						containerExists = false
						return "", nil
					default:
						t.Fatalf("unexpected command: %v", args)
						return "", nil
					}
				}}
				oldRunner, oldNative, oldOptIn := appCommandRunner, appNativeOllama, appHostNetwork
				t.Cleanup(func() { appCommandRunner, appNativeOllama, appHostNetwork = oldRunner, oldNative, oldOptIn })
				appCommandRunner = func() apps.CommandRunner { return runner }
				appNativeOllama = func() bool { return true }
				appHostNetwork = false
				switch command {
				case "install":
					err = runAppInstall(appInstallCmd, []string{"ollama-webui"})
				case "start":
					err = runAppStart(appStartCmd, []string{"ollama-webui"})
				case "startup":
					reconcileInstalledWebUI(context.Background())
				case "uninstall":
					err = runAppUninstall(appUninstallCmd, []string{"ollama-webui"})
				}
				if err != nil {
					t.Fatal(err)
				}
				reloaded, err := apps.LoadState()
				if err != nil {
					t.Fatal(err)
				}
				got, ok := reloaded.Get("ollama-webui")
				if command == "uninstall" {
					if ok {
						t.Fatalf("uninstall retained pending record: %+v", got)
					}
				} else if !ok || got.ContainerID != id[:12] || !containerExists {
					t.Fatalf("recovery incomplete: %+v, exists=%v", got, containerExists)
				}
			})
		}
	}
}

func TestAppNodeDirRefusesGlobalContainerMutations(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())
	t.Setenv("CITADEL_NODE_DIR", t.TempDir())
	if err := runAppInstall(appInstallCmd, []string{"ollama-webui"}); err == nil || !strings.Contains(err.Error(), "--node-dir") {
		t.Fatalf("install override = %v", err)
	}
	if err := runAppStart(appStartCmd, []string{"ollama-webui"}); err == nil || !strings.Contains(err.Error(), "--node-dir") {
		t.Fatalf("start override = %v", err)
	}
}

func TestAppComposePeerPrecedesNativePortProbe(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())
	called := false
	got := webUIUsesNativeOllamaWith(func() bool { return true }, func() bool { called = true; return true })
	if got || called {
		t.Fatalf("compose peer lost priority: native=%v probe=%v", got, called)
	}
}

func TestAppListCommand(t *testing.T) {
	// Use a temp home so state file is empty (no Docker calls needed).
	useCmdFixtureHome(t, t.TempDir())

	// runAppList writes to os.Stdout via tabwriter; we just verify it
	// runs without error. The tabwriter output is visible in -v mode.
	err := runAppList(appListCmd, nil)
	if err != nil {
		t.Fatalf("runAppList() error = %v", err)
	}
}

func TestAppStopNotInstalled(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())

	err := runAppStop(appStopCmd, []string{"code-server"})
	if err == nil {
		t.Fatal("runAppStop() expected error for not-installed app")
	}
	if err.Error() != "app code-server is not installed" {
		t.Errorf("runAppStop() error = %q, want %q", err.Error(), "app code-server is not installed")
	}
}

func TestAppStartNotInstalled(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())

	err := runAppStart(appStartCmd, []string{"jupyter"})
	if err == nil {
		t.Fatal("runAppStart() expected error for not-installed app")
	}
	if err.Error() != "app jupyter is not installed. Run 'citadel app install jupyter' first" {
		t.Errorf("unexpected error: %q", err.Error())
	}
}

func TestAppUninstallNotInstalled(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())

	err := runAppUninstall(appUninstallCmd, []string{"filebrowser"})
	if err == nil {
		t.Fatal("runAppUninstall() expected error for not-installed app")
	}
	if err.Error() != "app filebrowser is not installed" {
		t.Errorf("unexpected error: %q", err.Error())
	}
}

func TestAppInstallUnknownApp(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())

	err := runAppInstall(appInstallCmd, []string{"nonexistent-app"})
	if err == nil {
		t.Fatal("runAppInstall() expected error for unknown app")
	}
}

func TestAppStatusEmpty(t *testing.T) {
	useCmdFixtureHome(t, t.TempDir())

	// Should print "no apps installed" message and not error.
	err := runAppStatus(appStatusCmd, nil)
	if err != nil {
		t.Fatalf("runAppStatus() error = %v", err)
	}
}
