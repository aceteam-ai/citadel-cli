package cirunner

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func testSpec() SlotSpec {
	return SlotSpec{
		ID:           "abc123",
		Image:        DefaultRunnerImage,
		Budget:       SlotBudget{VCPU: 2, MemoryMB: 6144, PidsLimit: 4096},
		SlotDir:      "/srv/ci/slots/abc123",
		EngineSocket: "/run/user/990/podman/podman.sock",
	}
}

func argValue(args []string, flag string) []string {
	var out []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			out = append(out, args[i+1])
		}
	}
	return out
}

func TestBuildRunArgs(t *testing.T) {
	args := BuildRunArgs(testSpec())
	joined := strings.Join(args, " ")
	if args[0] != "run" || args[1] != "--rm" || args[2] != "-i" {
		t.Fatalf("slot must run attached, stdin open, removed on exit: %v", args[:3])
	}
	for _, want := range []string{
		"--name citadel-ci-slot-abc123",
		"--label " + ContainerLabel + "=abc123",
		"--userns keep-id:uid=1001,gid=1001",
		"--cpus 2", "--memory 6144m", "--memory-swap 6144m", "--pids-limit 4096",
		"--cap-drop ALL",
		"-e DOCKER_HOST=unix:///var/run/docker.sock",
		"--entrypoint /bin/bash " + DefaultRunnerImage + " -c ",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv missing %q\n%s", want, joined)
		}
	}
	mounts := argValue(args, "--mount")
	wantMounts := []string{
		"type=bind,source=/srv/ci/slots/abc123/work,target=/srv/ci/slots/abc123/work",
		"type=bind,source=/srv/ci/slots/abc123/facts,target=/citadel-ci/facts",
		"type=bind,source=/srv/ci/slots/abc123/hooks,target=/citadel-ci/hooks,readonly",
		"type=bind,source=/run/user/990/podman/podman.sock,target=/var/run/docker.sock",
	}
	if strings.Join(mounts, "\n") != strings.Join(wantMounts, "\n") {
		t.Fatalf("mounts:\n%s\nwant:\n%s", strings.Join(mounts, "\n"), strings.Join(wantMounts, "\n"))
	}
	// No host network, no privilege, no device passthrough, no -v.
	for _, bad := range []string{"--network", "--net", "--privileged", "--device", "-v", "--volume", "--pid", "--ipc", "--security-opt"} {
		for _, a := range args {
			if a == bad || strings.HasPrefix(a, bad+"=") {
				t.Errorf("argv must not contain %s", bad)
			}
		}
	}
	// The JIT config never travels in argv or env: only the stdin reader.
	if strings.Contains(joined, "JITCONFIG=") || strings.Contains(joined, "--jitconfig") {
		t.Fatal("argv must not carry the runner config")
	}
	if !strings.Contains(handoffScript, "read -r ACTIONS_RUNNER_INPUT_JITCONFIG") {
		t.Fatal("the slot must read the runner config from stdin")
	}
}

func TestParseHookFactsValidates(t *testing.T) {
	in := strings.Join([]string{
		"repo=aceteam-ai/aceteam",
		"workflow_run_id=1234567890",
		"run_attempt=2",
		"job=migration-version-check",
		"runner_os=Linux",
		"runner_arch=X64",
		"extra=ignored",
	}, "\n")
	f := parseHookFacts(strings.NewReader(in))
	want := hookFacts{Repo: "aceteam-ai/aceteam", WorkflowRunID: 1234567890, RunAttempt: 2, Job: "migration-version-check", OS: "Linux", Arch: "X64"}
	if f != want {
		t.Fatalf("got %+v want %+v", f, want)
	}
	bad := parseHookFacts(strings.NewReader(strings.Join([]string{
		"repo=../../etc/passwd",
		"workflow_run_id=12; rm -rf /",
		"run_attempt=99999999",
		"job=a b",
		"runner_os=Linux\x1b[31m",
	}, "\n")))
	if bad != (hookFacts{}) {
		t.Fatalf("malformed job-reported values must be dropped: %+v", bad)
	}
}

func TestParseRunnerLine(t *testing.T) {
	cases := []struct {
		line string
		want runnerEvent
		ok   bool
	}{
		{"2026-12-19 10:00:00Z: Listening for Jobs", runnerEvent{listening: true}, true},
		{"2026-12-19 10:00:05Z: Running job: Migration Version Uniqueness", runnerEvent{started: true, jobName: "Migration Version Uniqueness"}, true},
		{"2026-12-19 10:03:00Z: Job Migration Version Uniqueness completed with result: Succeeded", runnerEvent{completed: true, conclusion: ConclusionSuccess}, true},
		{"2026-12-19 10:03:00Z: Job x completed with result: Failed", runnerEvent{completed: true, conclusion: ConclusionFailure}, true},
		{"2026-12-19 10:03:00Z: Job x completed with result: Canceled", runnerEvent{completed: true, conclusion: ConclusionCancelled}, true},
		{"Connected to GitHub", runnerEvent{}, false},
	}
	for _, c := range cases {
		got, ok := parseRunnerLine(c.line)
		if ok != c.ok || got != c.want {
			t.Errorf("%q: got %+v %v", c.line, got, ok)
		}
	}
}

func TestSecretNeverRenders(t *testing.T) {
	const raw = "SENTINEL-JIT-CONFIG-VALUE"
	a := ArmRequest{SlotID: "abc123", JITConfig: NewSecret(raw)}
	b, _ := json.Marshal(a)
	for _, s := range []string{fmt.Sprint(a), fmt.Sprintf("%+v", a), fmt.Sprintf("%#v", a), string(b), fmt.Sprint(NewSecret(raw))} {
		if strings.Contains(s, raw) {
			t.Fatalf("a rendering leaked the runner config: %s", s)
		}
	}
	// The handoff encoder is the one place it is serialized, and it decodes
	// back intact.
	enc, err := encodeRequest(Request{Op: OpArm, Arm: &a})
	if err != nil || !strings.Contains(string(enc), raw) {
		t.Fatalf("handoff encoding lost the config: %v", err)
	}
	dec, err := decodeRequest(enc)
	if err != nil || dec.Arm.JITConfig.Reveal() != raw {
		t.Fatalf("handoff decoding lost the config: %v", err)
	}
}
