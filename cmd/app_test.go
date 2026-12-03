package cmd

import (
	"runtime"
	"strings"
	"testing"
)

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
