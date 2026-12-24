package cirunner

import (
	"bufio"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Fixed in-container paths. The work folder is the one exception: it is
// mounted at its identical host path, because the runner hands host paths to
// the engine when it creates job and service containers.
const (
	containerFactsDir  = "/citadel-ci/facts"
	containerHooksDir  = "/citadel-ci/hooks"
	containerEngineSoc = "/var/run/docker.sock"
	jobStartedHook     = "job-started.sh"
	factsFile          = "job.env"
	// runnerUID is the runner image's unprivileged user. The CI account is
	// mapped onto it (keep-id), so host files the slot writes stay owned by
	// the CI account.
	runnerUID = 1001
)

// ContainerLabel marks every slot container, so a supervisor restart can find
// and remove slots a previous run left behind.
const ContainerLabel = "aceteam.ci.slot"

var slotIDRe = regexp.MustCompile(`^[a-z0-9]{4,24}$`)

// ValidSlotID reports whether id is a well-formed slot id.
func ValidSlotID(id string) bool { return slotIDRe.MatchString(id) }

// ContainerName is the slot container's engine name.
func ContainerName(id string) string { return "citadel-ci-slot-" + id }

// SlotSpec is everything the run argv depends on.
type SlotSpec struct {
	ID           string
	Image        string
	Budget       SlotBudget
	SlotDir      string
	EngineSocket string
}

// WorkDir is the slot's work folder on the host, mounted at the same path.
func (s SlotSpec) WorkDir() string { return filepath.Join(s.SlotDir, "work") }

// FactsDir holds the job-started hook's output.
func (s SlotSpec) FactsDir() string { return filepath.Join(s.SlotDir, "facts") }

// HooksDir holds the read-only hook scripts.
func (s SlotSpec) HooksDir() string { return filepath.Join(s.SlotDir, "hooks") }

// handoffScript reads the JIT config from stdin into the runner's input
// variable and execs the runner. The config never appears in argv, in the
// engine's stored container config, or on disk; the runner clears the
// variable from the job environment after reading it.
const handoffScript = `IFS= read -r ACTIONS_RUNNER_INPUT_JITCONFIG || exit 64; ` +
	`[ -n "$ACTIONS_RUNNER_INPUT_JITCONFIG" ] || exit 64; ` +
	`export ACTIONS_RUNNER_INPUT_JITCONFIG; exec /home/runner/run.sh`

// defaultCaps is the capability set a job needs for in-container sudo
// (package installs), everything else dropped. Under rootless Podman these
// are capabilities inside the CI account's user namespace only.
var defaultCaps = []string{
	"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL",
	"SETGID", "SETUID", "SETPCAP", "NET_BIND_SERVICE", "SETFCAP",
}

// BuildRunArgs returns the engine args (after the binary) for one slot. The
// container runs attached with stdin open so the JIT config can be written to
// it, and is removed when the runner exits (--rm).
func BuildRunArgs(s SlotSpec) []string {
	mount := func(src, dst string, ro bool) string {
		v := "type=bind,source=" + src + ",target=" + dst
		if ro {
			v += ",readonly"
		}
		return v
	}
	args := []string{
		"run", "--rm", "-i",
		"--name", ContainerName(s.ID),
		"--label", ContainerLabel + "=" + s.ID,
		"--pull", "missing",
		"--userns", fmt.Sprintf("keep-id:uid=%d,gid=%d", runnerUID, runnerUID),
		"--cpus", strconv.Itoa(s.Budget.VCPU),
		"--memory", fmt.Sprintf("%dm", s.Budget.MemoryMB),
		"--memory-swap", fmt.Sprintf("%dm", s.Budget.MemoryMB),
		"--pids-limit", strconv.Itoa(s.Budget.PidsLimit),
		"--cap-drop", "ALL",
		"--cap-add", strings.Join(defaultCaps, ","),
		"--mount", mount(s.WorkDir(), s.WorkDir(), false),
		"--mount", mount(s.FactsDir(), containerFactsDir, false),
		"--mount", mount(s.HooksDir(), containerHooksDir, true),
		"--mount", mount(s.EngineSocket, containerEngineSoc, false),
		"-e", "DOCKER_HOST=unix://" + containerEngineSoc,
		"-e", "ACTIONS_RUNNER_HOOK_JOB_STARTED=" + containerHooksDir + "/" + jobStartedHook,
		"--entrypoint", "/bin/bash",
		s.Image,
		"-c", handoffScript,
	}
	return args
}

// JobStartedHookScript records the job's identity facts. It runs inside the
// slot as the runner user when a job starts; it writes only to the slot's own
// facts directory and always exits 0 so it can never fail a job.
const JobStartedHookScript = `#!/bin/sh
f=` + containerFactsDir + "/" + factsFile + `
{
  printf 'repo=%s\n' "${GITHUB_REPOSITORY:-}"
  printf 'workflow_run_id=%s\n' "${GITHUB_RUN_ID:-}"
  printf 'run_attempt=%s\n' "${GITHUB_RUN_ATTEMPT:-}"
  printf 'job=%s\n' "${GITHUB_JOB:-}"
  printf 'runner_os=%s\n' "${RUNNER_OS:-}"
  printf 'runner_arch=%s\n' "${RUNNER_ARCH:-}"
} > "$f.tmp" 2>/dev/null && mv -f "$f.tmp" "$f" 2>/dev/null
exit 0
`

var (
	factRepoRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	factJobRe  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	factWordRe = regexp.MustCompile(`^[A-Za-z0-9]{1,16}$`)
	factNumRe  = regexp.MustCompile(`^[0-9]{1,19}$`)
)

// hookFacts is what the job-started hook reported, validated.
type hookFacts struct {
	Repo          string
	WorkflowRunID int64
	RunAttempt    int
	Job           string
	OS            string
	Arch          string
}

// parseHookFacts reads the hook's key=value file. The file is written by the
// job, so every value is validated and anything malformed is dropped.
func parseHookFacts(r io.Reader) hookFacts {
	var f hookFacts
	sc := bufio.NewScanner(io.LimitReader(r, 8<<10))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		switch k {
		case "repo":
			if factRepoRe.MatchString(v) {
				f.Repo = v
			}
		case "workflow_run_id":
			if factNumRe.MatchString(v) {
				f.WorkflowRunID, _ = strconv.ParseInt(v, 10, 64)
			}
		case "run_attempt":
			if factNumRe.MatchString(v) && len(v) <= 6 {
				f.RunAttempt, _ = strconv.Atoi(v)
			}
		case "job":
			if factJobRe.MatchString(v) {
				f.Job = v
			}
		case "runner_os":
			if factWordRe.MatchString(v) {
				f.OS = v
			}
		case "runner_arch":
			if factWordRe.MatchString(v) {
				f.Arch = v
			}
		}
	}
	return f
}

// Runner console lines the supervisor tracks. The runner prints
// "<timestamp>: Running job: <name>" when it takes a job and
// "<timestamp>: Job <name> completed with result: <Result>" when it ends.
var (
	listeningRe    = regexp.MustCompile(`Listening for Jobs`)
	runningJobRe   = regexp.MustCompile(`Running job: (.{1,200})$`)
	jobCompletedRe = regexp.MustCompile(`Job .{1,200} completed with result: ([A-Za-z]+)`)
)

// runnerEvent is one tracked console line.
type runnerEvent struct {
	listening  bool
	started    bool
	jobName    string
	completed  bool
	conclusion string
}

func parseRunnerLine(line string) (runnerEvent, bool) {
	line = strings.TrimRight(line, "\r")
	if m := jobCompletedRe.FindStringSubmatch(line); m != nil {
		return runnerEvent{completed: true, conclusion: mapConclusion(m[1])}, true
	}
	if m := runningJobRe.FindStringSubmatch(line); m != nil {
		return runnerEvent{started: true, jobName: sanitizeJobName(m[1])}, true
	}
	if listeningRe.MatchString(line) {
		return runnerEvent{listening: true}, true
	}
	return runnerEvent{}, false
}

func mapConclusion(result string) string {
	switch strings.ToLower(result) {
	case "succeeded":
		return ConclusionSuccess
	case "canceled", "cancelled":
		return ConclusionCancelled
	default:
		return ConclusionFailure
	}
}

func sanitizeJobName(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	out := []rune(b.String())
	if len(out) > 120 {
		out = out[:120]
	}
	return string(out)
}
