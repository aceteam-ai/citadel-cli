package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func managedServiceRestartFixture(t *testing.T, status, restarts string) (string, string) {
	t.Helper()
	t.Setenv("CITADEL_NODE_DIR", "")
	previousForce := forceRecreate
	forceRecreate = false
	t.Cleanup(func() { forceRecreate = previousForce })
	dir := writeManifestWithServices(t, []Service{{Name: "sample", Type: "docker", ComposeFile: "services/sample.yml"}})
	composePath := filepath.Join(dir, "services", "sample.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  sample:\n    image: example.invalid/sample:1\n    container_name: citadel-sample\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	logPath := filepath.Join(bin, "calls.log")
	countPath := filepath.Join(bin, "restart-count")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_LOG"
case "$1" in
  info) exit 0 ;;
  inspect)
    case "$3" in
      '{{.State.Status}}') printf '%s\n' "$FAKE_STATUS" ;;
      '{{.RestartCount}}')
        if [ "$FAKE_RESTARTS" = rising ]; then
          if [ -f "$FAKE_COUNT" ]; then read -r n < "$FAKE_COUNT"; else n=0; fi
          n=$((n+1)); printf '%s\n' "$n" > "$FAKE_COUNT"; printf '%s\n' "$n"
        else
          printf '%s\n' "$FAKE_RESTARTS"
        fi ;;
    esac ;;
  rm|compose) exit 0 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CITADEL_CONTAINER_RUNTIME", "docker")
	t.Setenv("FAKE_LOG", logPath)
	t.Setenv("FAKE_COUNT", countPath)
	t.Setenv("FAKE_STATUS", status)
	t.Setenv("FAKE_RESTARTS", restarts)
	return composePath, logPath
}

func captureServiceStartOutput(t *testing.T, start func() error) (string, error) {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "start-output")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	old := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = old }()
	startErr := start()
	data, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(data), startErr
}

func TestWorkerManagedContainerRestartReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name, status, restarts             string
		wantCompose, wantRemove, wantForce bool
	}{
		{name: "stopped", status: "exited", restarts: "0", wantCompose: true, wantRemove: true},
		{name: "rising restarts despite running", status: "running", restarts: "rising", wantCompose: true, wantForce: true},
		{name: "stable running with past restarts", status: "running", restarts: "4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, logPath := managedServiceRestartFixture(t, tc.status, tc.restarts)
			empty, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			defer empty.Close()
			oldIn := os.Stdin
			os.Stdin = empty
			defer func() { os.Stdin = oldIn }()
			output, err := captureServiceStartOutput(t, func() error {
				startManagedServicesForHost(context.Background(), func() int { return 0 }, func(string) bool { return false }, func(string, string) (bool, error) { t.Fatal("unexpected native start"); return false, nil }, func(string) (string, bool) { return "", false })
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(output, "Recreate container?") {
				t.Fatalf("worker prompted with empty stdin: %s", output)
			}
			calls, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			log := string(calls)
			if got := strings.Contains(log, "compose -f "); got != tc.wantCompose {
				t.Errorf("compose = %t, want %t: %s", got, tc.wantCompose, log)
			}
			if got := strings.Contains(log, "rm -f citadel-sample"); got != tc.wantRemove {
				t.Errorf("remove = %t, want %t: %s", got, tc.wantRemove, log)
			}
			if got := strings.Contains(log, "--force-recreate"); got != tc.wantForce {
				t.Errorf("force recreate = %t, want %t: %s", got, tc.wantForce, log)
			}
		})
	}
}

func TestExplicitStartRefusesEOFInsteadOfRecreating(t *testing.T) {
	composePath, logPath := managedServiceRestartFixture(t, "exited", "0")
	empty, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	oldIn := os.Stdin
	os.Stdin = empty
	defer func() { os.Stdin = oldIn }()
	output, startErr := captureServiceStartOutput(t, func() error {
		return startServiceForHost("sample", composePath, func() int { return 0 }, func(string) (string, bool) { return "", false })
	})
	if startErr == nil || !strings.Contains(startErr.Error(), "interactive terminal") || !strings.Contains(startErr.Error(), "--force") || !strings.Contains(output, "Recreate container?") {
		t.Fatalf("explicit EOF start: output=%q error=%v", output, startErr)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "rm -f") || strings.Contains(string(calls), "compose -f") {
		t.Fatalf("explicit EOF modified the container: %s", calls)
	}
}

// Answers piped for several prompts in one run must each reach their own
// prompt: the first start consumes only its line, so the second sees "n".
func TestExplicitStartPipedAnswersReachEachPrompt(t *testing.T) {
	composePath, logPath := managedServiceRestartFixture(t, "exited", "0")
	answers, err := os.CreateTemp(t.TempDir(), "answers")
	if err != nil {
		t.Fatal(err)
	}
	defer answers.Close()
	if _, err := answers.WriteString("y\nn\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := answers.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	oldIn := os.Stdin
	os.Stdin = answers
	defer func() { os.Stdin = oldIn }()
	start := func() error {
		return startServiceForHost("sample", composePath, func() int { return 0 }, func(string) (string, bool) { return "", false })
	}
	if _, err := captureServiceStartOutput(t, start); err != nil {
		t.Fatalf("first start (answer y): %v", err)
	}
	calls, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "rm -f citadel-sample") {
		t.Fatalf("confirmed start did not recreate: %s", calls)
	}
	if err := os.Truncate(logPath, 0); err != nil {
		t.Fatal(err)
	}
	_, secondErr := captureServiceStartOutput(t, start)
	if secondErr == nil || !strings.Contains(secondErr.Error(), "chose not to recreate") {
		t.Fatalf("second start (answer n): %v", secondErr)
	}
	calls, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "rm -f") || strings.Contains(string(calls), "compose -f") {
		t.Fatalf("declined start modified the container: %s", calls)
	}
}
