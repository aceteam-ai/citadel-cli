package apps

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type migrationStep struct {
	prefix string
	output string
	err    error
}

type migrationRunner struct {
	t     *testing.T
	steps []migrationStep
	calls []string
}

func (r *migrationRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.t.Helper()
	call := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, call)
	if len(r.steps) == 0 || !strings.HasPrefix(call, r.steps[0].prefix) {
		r.t.Fatalf("unexpected command %q; next step = %+v", call, r.steps)
	}
	step := r.steps[0]
	r.steps = r.steps[1:]
	return step.output, step.err
}

func legacyWebUIInspect(id, dataDir string) string {
	return `{"Id":"` + id + `","Config":{"Image":"ghcr.io/open-webui/open-webui:main","Env":["OLLAMA_BASE_URL=http://host.docker.internal:11434"]},"State":{"Running":true},"HostConfig":{"NetworkMode":"default","RestartPolicy":{"Name":"unless-stopped"},"PortBindings":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"8103"}]}},"Mounts":[{"Source":"` + dataDir + `/data","Destination":"/app/backend/data"}],"NetworkSettings":{"Networks":{"bridge":{}},"Ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"8103"}]}}}`
}

func stoppedLegacyWebUIInspect(id, dataDir string) string {
	inspect := legacyWebUIInspect(id, dataDir)
	inspect = strings.Replace(inspect, `"Running":true`, `"Running":false`, 1)
	return strings.Replace(inspect, `"NetworkSettings":{"Networks":{"bridge":{}},"Ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"8103"}]}`, `"NetworkSettings":{"Networks":{"bridge":{}},"Ports":{}`, 1)
}

func hostWebUIInspect(id, dataDir string) string {
	return `{"Id":"` + id + `","Config":{"Image":"ghcr.io/open-webui/open-webui:main","Env":["OLLAMA_BASE_URL=http://127.0.0.1:11434","HOST=127.0.0.1","PORT=8103"],"Labels":{"ai.aceteam.citadel.webui-migration":"1"}},"State":{"Running":true},"HostConfig":{"NetworkMode":"host","RestartPolicy":{"Name":"unless-stopped"}},"Mounts":[{"Source":"` + dataDir + `/data","Destination":"/app/backend/data"}]}`
}

func pendingWebUIState(t *testing.T) *State {
	t.Helper()
	state := webUIState(t, strings.Repeat("a", 64))
	state.Set(InstalledApp{Name: webUIName, Image: OllamaWebUIManifest(true).Image, HostPort: 8103, HostNetwork: true})
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	return state
}

const absentInspect = "Error: No such object: citadel-app-ollama-webui"

var errAbsent = errors.New("exit status 1")

var nativeRecovery = PendingRecoveryOptions{Native: true}

const inspectPendingStep = "docker inspect --format {{json .}} citadel-app-ollama-webui"

func pendingHostInspect(id, dataDir, label string) string {
	return strings.Replace(hostWebUIInspect(id, dataDir), webUIMigrationLabel+`":"1"`, webUIPendingLabel+`":"`+label+`"`, 1)
}

func setPendingAttempt(t *testing.T, state *State, attempt string) {
	t.Helper()
	installed, _ := state.Get(webUIName)
	installed.PendingAttempt = attempt
	state.Set(installed)
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverPendingWebUI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	for _, existing := range []bool{false, true} {
		t.Run(map[bool]string{false: "before_run", true: "after_run"}[existing], func(t *testing.T) {
			state := pendingWebUIState(t)
			dataDir, _ := AppDataDir(webUIName)
			id := strings.Repeat("b", 64)
			steps := []migrationStep{{inspectPendingStep, absentInspect, errAbsent}}
			if existing {
				steps[0] = migrationStep{inspectPendingStep, pendingHostInspect(id, dataDir, legacyPendingAttempt), nil}
			} else {
				steps = append(steps,
					migrationStep{"docker image inspect --format {{.Id}} " + OllamaWebUIManifest(true).Image, "sha256:" + id, nil},
					migrationStep{"docker run -d", id, nil})
			}
			runner := &migrationRunner{t: t, steps: steps}
			notice, err := RecoverPendingWebUI(context.Background(), runner, state, nativeRecovery)
			if err != nil || notice != "" {
				t.Fatalf("recover = %q, %v", notice, err)
			}
			if len(runner.steps) != 0 {
				t.Fatalf("unconsumed commands: %+v", runner.steps)
			}
			got, _ := state.Get(webUIName)
			if got.ContainerID != id[:12] {
				t.Fatalf("recovered ID = %q", got.ContainerID)
			}
			if !existing && (got.PendingAttempt == "" || !strings.Contains(runner.calls[2], webUIPendingLabel+"="+got.PendingAttempt)) {
				t.Fatalf("fresh container lacks this attempt's label: %+v %q", got, runner.calls[2])
			}
			saved, err := state.reload()
			if err != nil {
				t.Fatal(err)
			}
			if s, _ := saved.Get(webUIName); s != got {
				t.Fatalf("saved %+v, in memory %+v", s, got)
			}
		})
	}
}

func TestRecoverPendingWebUIRefusesUnknownContainer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	state := pendingWebUIState(t)
	dataDir, _ := AppDataDir(webUIName)
	runner := &migrationRunner{t: t, steps: []migrationStep{{inspectPendingStep, hostWebUIInspect(strings.Repeat("b", 64), dataDir), nil}}}
	_, err := RecoverPendingWebUI(context.Background(), runner, state, nativeRecovery)
	if err == nil || !strings.Contains(err.Error(), "citadel app uninstall ollama-webui --keep-data") ||
		!strings.Contains(err.Error(), "docker inspect citadel-app-ollama-webui") {
		t.Fatalf("unknown container accepted or guidance missing: %v", err)
	}
	if got, _ := state.Get(webUIName); got.ContainerID != "" {
		t.Fatalf("unknown container adopted: %+v", got)
	}
}

func TestRecoverPendingWebUIRefusesMismatchedContainer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	id := strings.Repeat("b", 64)
	label := `"` + webUIPendingLabel + `":"attempt-a"`
	cases := map[string][2]string{
		"image":   {"open-webui:main", "open-webui:other"},
		"port":    {"PORT=8103", "PORT=9000"},
		"mount":   {`/data","Destination"`, `/other","Destination"`},
		"network": {`"NetworkMode":"host"`, `"NetworkMode":"bridge"`},
		"attempt": {label, `"` + webUIPendingLabel + `":"attempt-b"`},
		"legacy":  {label, `"` + webUIPendingLabel + `":"1"`},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			state := pendingWebUIState(t)
			setPendingAttempt(t, state, "attempt-a")
			dataDir, _ := AppDataDir(webUIName)
			original := pendingHostInspect(id, dataDir, "attempt-a")
			inspected := strings.Replace(original, change[0], change[1], 1)
			if inspected == original {
				t.Fatal("fixture change did not apply")
			}
			runner := &migrationRunner{t: t, steps: []migrationStep{{inspectPendingStep, inspected, nil}}}
			if _, err := RecoverPendingWebUI(context.Background(), runner, state, nativeRecovery); err == nil || !strings.Contains(err.Error(), "--keep-data") {
				t.Fatalf("mismatched container accepted: %v", err)
			}
			if got, _ := state.Get(webUIName); got.ContainerID != "" {
				t.Fatalf("mismatched container adopted: %+v", got)
			}
		})
	}
}

func TestRecoverPendingWebUIRetryAdoptsSameAttempt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	state := pendingWebUIState(t)
	setPendingAttempt(t, state, "attempt-a")
	dataDir, _ := AppDataDir(webUIName)
	id := strings.Repeat("b", 64)
	runner := &migrationRunner{t: t, steps: []migrationStep{{inspectPendingStep, pendingHostInspect(id, dataDir, "attempt-a"), nil}}}
	if _, err := RecoverPendingWebUI(context.Background(), runner, state, nativeRecovery); err != nil {
		t.Fatal(err)
	}
	if got, _ := state.Get(webUIName); got.ContainerID != id[:12] || got.PendingAttempt != "attempt-a" {
		t.Fatalf("retry did not adopt its own container: %+v", got)
	}
}

func TestRecoverPendingWebUIAdoptsStoppedContainerWithNotice(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	state := pendingWebUIState(t)
	dataDir, _ := AppDataDir(webUIName)
	id := strings.Repeat("b", 64)
	created := strings.Replace(pendingHostInspect(id, dataDir, legacyPendingAttempt), `"Running":true`, `"Running":false`, 1)
	runner := &migrationRunner{t: t, steps: []migrationStep{{inspectPendingStep, created, nil}}}
	notice, err := RecoverPendingWebUI(context.Background(), runner, state, nativeRecovery)
	if err != nil || notice != AdoptedStoppedNotice {
		t.Fatalf("stopped adoption = %q, %v", notice, err)
	}
	if got, _ := state.Get(webUIName); got.ContainerID != id[:12] {
		t.Fatalf("stopped container not adopted: %+v", got)
	}
}

func TestRecoverPendingWebUIRefusesInspectFailure(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	for _, failure := range []error{
		errors.New("permission denied while trying to connect to the Docker daemon socket"),
		errors.New(`exec: "docker": executable file not found in $PATH`),
	} {
		state := pendingWebUIState(t)
		runner := &migrationRunner{t: t, steps: []migrationStep{{inspectPendingStep, "", failure}}}
		if _, err := RecoverPendingWebUI(context.Background(), runner, state, nativeRecovery); err == nil {
			t.Fatalf("inspect failure %q read as absence", failure)
		}
		if len(runner.calls) != 1 {
			t.Fatalf("recovery acted after inspect failure: %v", runner.calls)
		}
	}
}

func TestRecoverPendingWebUIRefusesWhenOllamaNoLongerNative(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	state := pendingWebUIState(t)
	runner := &migrationRunner{t: t}
	_, err := RecoverPendingWebUI(context.Background(), runner, state, PendingRecoveryOptions{AllowPull: true})
	if err == nil || !strings.Contains(err.Error(), "no longer") || !strings.Contains(err.Error(), "--keep-data") {
		t.Fatalf("non-native resume accepted: %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("recovery ran commands: %v", runner.calls)
	}
}

func TestRecoverPendingWebUIStartupDoesNotPull(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	image := OllamaWebUIManifest(true).Image
	for name, step := range map[string]migrationStep{
		"absent": {"docker image inspect", "Error: No such image: " + image, errAbsent},
		"error":  {"docker image inspect", "", errors.New("daemon unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			state := pendingWebUIState(t)
			runner := &migrationRunner{t: t, steps: []migrationStep{{inspectPendingStep, absentInspect, errAbsent}, step}}
			if _, err := RecoverPendingWebUI(context.Background(), runner, state, nativeRecovery); err == nil {
				t.Fatal("startup recovery ran without a local image")
			}
			if got, _ := state.Get(webUIName); got.PendingAttempt != "" || got.ContainerID != "" {
				t.Fatalf("state changed without a run: %+v", got)
			}
		})
	}
}

func TestRecoverPendingWebUIReportsNameConflict(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	state := pendingWebUIState(t)
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{inspectPendingStep, absentInspect, errAbsent},
		{"docker run -d", `Error response from daemon: Conflict. The container name "/citadel-app-ollama-webui" is already in use by container "abc".`, errAbsent},
	}}
	_, err := RecoverPendingWebUI(context.Background(), runner, state, PendingRecoveryOptions{Native: true, AllowPull: true})
	if err == nil || !strings.Contains(err.Error(), "inspect it first") || !strings.Contains(err.Error(), "app data is kept") {
		t.Fatalf("conflict guidance missing: %v", err)
	}
}

func TestRecoverPendingWebUIKeepsConcurrentStateChanges(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("host networking is Linux-only")
	}
	dataDir := ""
	id := strings.Repeat("b", 64)
	adopt := func(t *testing.T, state *State) error {
		dataDir, _ = AppDataDir(webUIName)
		runner := &migrationRunner{t: t, steps: []migrationStep{{inspectPendingStep, pendingHostInspect(id, dataDir, legacyPendingAttempt), nil}}}
		_, err := RecoverPendingWebUI(context.Background(), runner, state, nativeRecovery)
		return err
	}

	// Another app recorded after this snapshot was loaded survives the save.
	state := pendingWebUIState(t)
	other, err := state.reload()
	if err != nil {
		t.Fatal(err)
	}
	other.Set(InstalledApp{Name: "jupyter", Image: "fixture", ContainerID: strings.Repeat("c", 12), HostPort: 8104})
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	if err := adopt(t, state); err != nil {
		t.Fatal(err)
	}
	saved, err := state.reload()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := saved.Get("jupyter"); !ok {
		t.Fatal("recovery saved a stale snapshot over a concurrent change")
	}
	if _, ok := state.Get("jupyter"); !ok {
		t.Fatal("caller snapshot was not refreshed")
	}

	// A concurrent change to the pending record itself refuses the commit.
	state = pendingWebUIState(t)
	other, _ = state.reload()
	changed, _ := other.Get(webUIName)
	changed.HostPort = 8105
	other.Set(changed)
	if err := other.Save(); err != nil {
		t.Fatal(err)
	}
	if err := adopt(t, state); err == nil || !strings.Contains(err.Error(), "changed during recovery") {
		t.Fatalf("stale pending record committed: %v", err)
	}
	saved, _ = state.reload()
	if got, _ := saved.Get(webUIName); got.ContainerID != "" || got.HostPort != 8105 {
		t.Fatalf("concurrent change overwritten: %+v", got)
	}
}

func TestContainerAbsentOnlyForMissingContainer(t *testing.T) {
	for output, want := range map[string]bool{
		"Error: No such object: citadel-app-x":          true,
		"Error response from daemon: No such container": true,
		`Error: no such object: "citadel-app-x"`:        true,
		"permission denied":                             false,
		"":                                              false,
	} {
		if got := ContainerAbsent(output, errAbsent); got != want {
			t.Fatalf("ContainerAbsent(%q) = %v", output, got)
		}
	}
	if ContainerAbsent("", errors.New(`exec: "docker": executable file not found in $PATH`)) {
		t.Fatal("missing docker binary read as an absent container")
	}
	if ContainerAbsent("No such object", nil) {
		t.Fatal("successful inspect read as absent")
	}
}

func peerInspect() string {
	return `{"Config":{"Labels":{"com.docker.compose.project":"example"}},"State":{"Running":true},"NetworkSettings":{"Networks":{"example_default":{}}}}`
}

func webUIState(t *testing.T, id string) *State {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	s := &State{Apps: map[string]InstalledApp{}, path: filepath.Join(home, "state.json")}
	s.Set(InstalledApp{Name: webUIName, Image: "ghcr.io/open-webui/open-webui:main", ContainerID: id[:12], HostPort: 8103})
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReconcileExistingWebUI(t *testing.T) {
	oldID := strings.Repeat("a", 64)
	newID := strings.Repeat("b", 64)
	state := webUIState(t, oldID)
	dataDir, _ := AppDataDir(webUIName)
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", legacyWebUIInspect(oldID, dataDir), nil},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui-migration-backup", "", errors.New("not found")},
		{"docker inspect --format {{json .}} citadel-ollama", peerInspect(), nil},
		{"docker rename citadel-app-ollama-webui citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker stop citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker inspect --format {{json .}} citadel-ollama", peerInspect(), nil},
		{"docker run -d", newID, nil},
		{"docker inspect --format {{.State.Status}} citadel-app-ollama-webui", "running", nil},
		{"docker rm -f citadel-app-ollama-webui-migration-backup", "", nil},
	}}
	if err := ReconcileOllamaWebUI(context.Background(), runner, state, false); err != nil {
		t.Fatal(err)
	}
	if len(runner.steps) != 0 {
		t.Fatalf("unconsumed steps: %+v", runner.steps)
	}
	if got, _ := state.Get(webUIName); got.ContainerID != newID[:12] {
		t.Fatalf("state ID = %q", got.ContainerID)
	}
	data, err := os.ReadFile(state.path)
	if err != nil || !strings.Contains(string(data), newID[:12]) {
		t.Fatalf("new container state was not saved: %v", err)
	}
	if !strings.Contains(runner.calls[6], "--network example_default") || !strings.Contains(runner.calls[6], "OLLAMA_BASE_URL=http://citadel-ollama:11434") {
		t.Fatal("replacement did not use the private engine network and URL")
	}
}

func TestReconcileWebUIRollsBackFailedRun(t *testing.T) {
	oldID := strings.Repeat("a", 64)
	state := webUIState(t, oldID)
	dataDir, _ := AppDataDir(webUIName)
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", legacyWebUIInspect(oldID, dataDir), nil},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui-migration-backup", "", errors.New("not found")},
		{"docker inspect --format {{json .}} citadel-ollama", peerInspect(), nil},
		{"docker rename citadel-app-ollama-webui citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker stop citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker inspect --format {{json .}} citadel-ollama", peerInspect(), nil},
		{"docker run -d", "", errors.New("run failed")},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", `{"Id":"` + strings.Repeat("b", 64) + `","Config":{"Image":"ghcr.io/open-webui/open-webui:main","Labels":{"ai.aceteam.citadel.webui-migration":"1"}}}`, nil},
		{"docker rm -f citadel-app-ollama-webui", "", nil},
		{"docker rename citadel-app-ollama-webui-migration-backup citadel-app-ollama-webui", "", nil},
		{"docker start citadel-app-ollama-webui", "", nil},
	}}
	if err := ReconcileOllamaWebUI(context.Background(), runner, state, false); err == nil {
		t.Fatal("failed replacement accepted")
	}
	if len(runner.steps) != 0 {
		t.Fatalf("rollback incomplete: %+v", runner.steps)
	}
	if got, _ := state.Get(webUIName); got.ContainerID != oldID[:12] {
		t.Fatalf("state changed after rollback: %q", got.ContainerID)
	}
}

func TestReconcileWebUIRefusesUnownedContainer(t *testing.T) {
	oldID := strings.Repeat("a", 64)
	state := webUIState(t, oldID)
	dataDir, _ := AppDataDir(webUIName)
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", legacyWebUIInspect(strings.Repeat("c", 64), dataDir), nil},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui-migration-backup", "", errors.New("not found")},
	}}
	if err := ReconcileOllamaWebUI(context.Background(), runner, state, false); err == nil {
		t.Fatal("unowned container accepted")
	}
	if len(runner.steps) != 0 {
		t.Fatalf("unexpected action: %+v", runner.steps)
	}
}

func TestReconcileWebUIRefusesModifiedContainer(t *testing.T) {
	oldID := strings.Repeat("a", 64)
	state := webUIState(t, oldID)
	dataDir, _ := AppDataDir(webUIName)
	modified := strings.Replace(legacyWebUIInspect(oldID, dataDir), `"Networks":{"bridge":{}}`, `"Networks":{"bridge":{},"extra":{}}`, 1)
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", modified, nil},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui-migration-backup", "", errors.New("not found")},
		{"docker inspect --format {{json .}} citadel-ollama", peerInspect(), nil},
	}}
	if err := ReconcileOllamaWebUI(context.Background(), runner, state, false); err == nil {
		t.Fatal("modified container accepted")
	}
	if len(runner.steps) != 0 {
		t.Fatalf("container was changed: %+v", runner.steps)
	}
}

func TestReconcileWebUIRollsBackStateSaveFailure(t *testing.T) {
	oldID := strings.Repeat("a", 64)
	newID := strings.Repeat("b", 64)
	state := webUIState(t, oldID)
	dataDir, _ := AppDataDir(webUIName)
	state.path = t.TempDir() // A directory cannot be replaced by state.Save.
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", legacyWebUIInspect(oldID, dataDir), nil},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui-migration-backup", "", errors.New("not found")},
		{"docker inspect --format {{json .}} citadel-ollama", peerInspect(), nil},
		{"docker rename citadel-app-ollama-webui citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker stop citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker inspect --format {{json .}} citadel-ollama", peerInspect(), nil},
		{"docker run -d", newID, nil},
		{"docker inspect --format {{.State.Status}} citadel-app-ollama-webui", "running", nil},
		{"docker rm -f citadel-app-ollama-webui", "", nil},
		{"docker rename citadel-app-ollama-webui-migration-backup citadel-app-ollama-webui", "", nil},
		{"docker start citadel-app-ollama-webui", "", nil},
	}}
	if err := ReconcileOllamaWebUI(context.Background(), runner, state, false); err == nil {
		t.Fatal("failed state save accepted")
	}
	if len(runner.steps) != 0 {
		t.Fatalf("rollback incomplete: %+v", runner.steps)
	}
	if got, _ := state.Get(webUIName); got.ContainerID != oldID[:12] {
		t.Fatalf("state changed after rollback: %q", got.ContainerID)
	}
}

func TestReconcileWebUIFinishesInterruptedCleanup(t *testing.T) {
	oldID := strings.Repeat("a", 64)
	newID := strings.Repeat("b", 64)
	state := webUIState(t, newID)
	dataDir, _ := AppDataDir(webUIName)
	newInspect := `{"Id":"` + newID + `","Config":{"Image":"ghcr.io/open-webui/open-webui:main","Env":["OLLAMA_BASE_URL=http://citadel-ollama:11434"],"Labels":{"ai.aceteam.citadel.webui-migration":"1"}},"State":{"Running":true}}`
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", newInspect, nil},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui-migration-backup", stoppedLegacyWebUIInspect(oldID, dataDir), nil},
		{"docker rm -f citadel-app-ollama-webui-migration-backup", "", nil},
	}}
	if err := ReconcileOllamaWebUI(context.Background(), runner, state, false); err != nil {
		t.Fatal(err)
	}
	if len(runner.steps) != 0 {
		t.Fatalf("cleanup incomplete: %+v", runner.steps)
	}
}

func TestReconcileNativeWebUILeavesHostGatewayInstallAlone(t *testing.T) {
	state := webUIState(t, strings.Repeat("a", 64))
	runner := &migrationRunner{t: t}
	if err := ReconcileOllamaWebUI(context.Background(), runner, state, true); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("native web UI was changed: %v", runner.calls)
	}
}

func TestLegacyNativeWebUINoticeDoesNotMutate(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native host networking is Linux-only")
	}
	oldID := strings.Repeat("a", 64)
	state := webUIState(t, oldID)
	dataDir, _ := AppDataDir(webUIName)
	runner := &migrationRunner{t: t, steps: []migrationStep{{"docker inspect --format {{json .}} citadel-app-ollama-webui", legacyWebUIInspect(oldID, dataDir), nil}}}
	notice, err := LegacyNativeWebUINotice(context.Background(), runner, state, true)
	if err != nil || !notice || len(runner.steps) != 0 || len(runner.calls) != 1 {
		t.Fatalf("legacy notice = %v, %v; calls = %v", notice, err, runner.calls)
	}
	if !strings.Contains(NativeWebUINotice, "--host-network") || !strings.Contains(NativeWebUINotice, "loopback-only") {
		t.Fatal("notice omitted the opt-in or isolation reason")
	}
}

func TestNativeWebUIStatusNoticeShowsRecordedOptInError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native host networking is Linux-only")
	}
	oldID := strings.Repeat("a", 64)
	state := webUIState(t, oldID)
	installed, _ := state.Get(webUIName)
	installed.HostNetwork = true
	installed.NetworkError = "migration requires manual review"
	state.Set(installed)
	dataDir, _ := AppDataDir(webUIName)
	runner := &migrationRunner{t: t, steps: []migrationStep{{"docker inspect --format {{json .}} citadel-app-ollama-webui", legacyWebUIInspect(oldID, dataDir), nil}}}
	notice, err := NativeWebUIStatusNotice(context.Background(), runner, state, true)
	if err != nil || !strings.Contains(notice, "opt-in recorded, not yet migrated") || !strings.Contains(notice, installed.NetworkError) {
		t.Fatalf("pending opt-in notice = %q, %v", notice, err)
	}
	if len(runner.calls) != 1 || len(runner.steps) != 0 {
		t.Fatalf("notice mutated the container: %v", runner.calls)
	}
}

func TestNativeWebUIStatusNoticeShowsInterruptedFreshInstall(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native host networking is Linux-only")
	}
	state := webUIState(t, strings.Repeat("a", 64))
	installed, _ := state.Get(webUIName)
	installed.HostNetwork = true
	installed.ContainerID = ""
	state.Set(installed)
	runner := &migrationRunner{t: t, steps: []migrationStep{{"docker inspect --format {{json .}} citadel-app-ollama-webui", "", errors.New("not found")}}}
	notice, err := NativeWebUIStatusNotice(context.Background(), runner, state, true)
	if err != nil || !strings.Contains(notice, "installation incomplete") {
		t.Fatalf("interrupted install notice = %q, %v", notice, err)
	}
}

func TestNativeWebUIOptInMigrationAndPersistence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native host networking is Linux-only")
	}
	oldID, newID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	state := webUIState(t, oldID)
	old, _ := state.Get(webUIName)
	old.HostNetwork = true // Explicit operator choice, before migration.
	state.Set(old)
	dataDir, _ := AppDataDir(webUIName)
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", legacyWebUIInspect(oldID, dataDir), nil},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui-migration-backup", "", errors.New("not found")},
		{"docker rename citadel-app-ollama-webui citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker stop citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker run -d", newID, nil},
		{"docker inspect --format {{.State.Status}} citadel-app-ollama-webui", "running", nil},
		{"docker rm -f citadel-app-ollama-webui-migration-backup", "", nil},
	}}
	if err := ReconcileOllamaWebUI(context.Background(), runner, state, true); err != nil {
		t.Fatal(err)
	}
	if len(runner.steps) != 0 || !strings.Contains(runner.calls[4], "--network host") || !strings.Contains(runner.calls[4], "HOST=127.0.0.1") {
		t.Fatalf("opt-in migration incomplete: %v", runner.calls)
	}
	bytes, err := os.ReadFile(state.path)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]InstalledApp
	if err := json.Unmarshal(bytes, &saved); err != nil {
		t.Fatal(err)
	}
	got := saved[webUIName]
	if !got.HostNetwork || got.ContainerID != newID[:12] {
		t.Fatalf("opt-in not durable: %+v", got)
	}
}

func TestNativeWebUIOptInRollback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native host networking is Linux-only")
	}
	oldID := strings.Repeat("a", 64)
	state := webUIState(t, oldID)
	old, _ := state.Get(webUIName)
	old.HostNetwork = true
	state.Set(old)
	dataDir, _ := AppDataDir(webUIName)
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", legacyWebUIInspect(oldID, dataDir), nil},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui-migration-backup", "", errors.New("not found")},
		{"docker rename citadel-app-ollama-webui citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker stop citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker run -d", "", errors.New("run failed")},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", "", errors.New("not found")},
		{"docker rename citadel-app-ollama-webui-migration-backup citadel-app-ollama-webui", "", nil},
		{"docker start citadel-app-ollama-webui", "", nil},
	}}
	if err := ReconcileOllamaWebUI(context.Background(), runner, state, true); err == nil {
		t.Fatal("failed migration accepted")
	}
	if len(runner.steps) != 0 {
		t.Fatalf("rollback incomplete: %+v", runner.steps)
	}
	got, _ := state.Get(webUIName)
	if got.ContainerID != oldID[:12] {
		t.Fatalf("state changed after rollback: %+v", got)
	}
}

func TestNativeWebUIRecoversCrashBetweenInstallAndSave(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("native host networking is Linux-only")
	}
	oldID, newID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	state := webUIState(t, oldID)
	old, _ := state.Get(webUIName)
	old.HostNetwork = true
	state.Set(old)
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(state.path)
	if err != nil {
		t.Fatal(err)
	}
	restarted := &State{Apps: map[string]InstalledApp{}, path: state.path}
	if err := json.Unmarshal(data, &restarted.Apps); err != nil {
		t.Fatal(err)
	}
	dataDir, _ := AppDataDir(webUIName)
	runner := &migrationRunner{t: t, steps: []migrationStep{
		{"docker inspect --format {{json .}} citadel-app-ollama-webui", hostWebUIInspect(newID, dataDir), nil},
		{"docker inspect --format {{json .}} citadel-app-ollama-webui-migration-backup", stoppedLegacyWebUIInspect(oldID, dataDir), nil},
		{"docker rm -f citadel-app-ollama-webui", "", nil},
		{"docker rename citadel-app-ollama-webui-migration-backup citadel-app-ollama-webui", "", nil},
		{"docker start citadel-app-ollama-webui", "", nil},
		{"docker rename citadel-app-ollama-webui citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker stop citadel-app-ollama-webui-migration-backup", "", nil},
		{"docker run -d", newID, nil},
		{"docker inspect --format {{.State.Status}} citadel-app-ollama-webui", "running", nil},
		{"docker rm -f citadel-app-ollama-webui-migration-backup", "", nil},
	}}
	if err := ReconcileOllamaWebUI(context.Background(), runner, restarted, true); err != nil {
		t.Fatal(err)
	}
	if len(runner.steps) != 0 {
		t.Fatalf("recovery incomplete: %+v", runner.steps)
	}
}
