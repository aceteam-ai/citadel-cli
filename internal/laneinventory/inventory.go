// Package laneinventory projects bounded, read-only lane metadata. Native
// observation is behind explicit seams; raw argv and git status never serialize.
package laneinventory

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/aceteam-ai/citadel-cli/internal/memory"
	"github.com/aceteam-ai/citadel-cli/internal/redact"
	"github.com/aceteam-ai/citadel-cli/internal/trust"
)

const (
	MaxBytes       = 64 << 10
	MaxPanes       = 128
	MaxProcesses   = 4096
	MaxArgBytes    = 32 << 10
	maxAllArgBytes = 8 << 20
	maxSecretBytes = 64 << 10
	maxRemotes     = 32
	maxRemoteBytes = 128
	// MaxTranscriptLanes bounds how many lanes get a transcript summary in one
	// report. Each summary reads at most a few MiB, so the cap bounds the work
	// of one collection as well as the size of the report.
	MaxTranscriptLanes = 16
	// MaxDigestRunes is the longest digest a report carries.
	MaxDigestRunes = 280
	Timeout        = 15 * time.Second
)

var ErrUnavailable = errors.New("lane inventory observation unavailable")

type RawPane struct {
	Session, Window, Target, Command, Cwd string
	PID                                   int32
	ServerPID                             int32
	TTY                                   string
	// Terminal marks a managed/recognized web terminal. No authenticated
	// caller identity currently reaches this collector, so omit it entirely.
	Terminal bool
}

type Process struct {
	PID, Parent, UID int32
	StartedAt        int64 // Unix milliseconds, matching the process observer.
	TTY              string
}

type Worktree struct {
	Path       string   `json:"path"`
	Remotes    []string `json:"remotes"`
	Branch     string   `json:"branch,omitempty"`
	Head       string   `json:"head"`
	Detached   bool     `json:"detached"`
	Ahead      *uint64  `json:"ahead,omitempty"` // nil means no upstream or unobserved.
	DirtyFiles uint64   `json:"dirty_files"`
}

type Capacity struct {
	Load1           *float64 `json:"load1,omitempty"`
	Load5           *float64 `json:"load5,omitempty"`
	NCPU            int      `json:"ncpu"`
	MemoryAvailable *uint64  `json:"memory_available_bytes,omitempty"`
	DiskAvailable   *uint64  `json:"disk_available_bytes,omitempty"`
}

// Transcript is the bounded index entry for a lane's harness conversation. It
// holds no body beyond Digest, which is scrubbed and at most MaxDigestRunes.
type Transcript struct {
	Available bool `json:"available"`
	Turns     int  `json:"turns"`
	// TurnsExact is false when Turns is a lower bound.
	TurnsExact     bool   `json:"turns_exact"`
	LastTurnAt     string `json:"last_turn_at,omitempty"`
	Bytes          int64  `json:"bytes"`
	AdapterVersion string `json:"adapter_version,omitempty"`
	Digest         string `json:"digest,omitempty"`
}

type Pane struct {
	Session         string      `json:"session"`
	Window          string      `json:"window"`
	Target          string      `json:"target"`
	Command         string      `json:"command"`
	Cwd             string      `json:"cwd"`
	StartedAt       *int64      `json:"started_at_ms,omitempty"`
	DeclaredSession string      `json:"declared_session,omitempty"`
	Harness         string      `json:"harness"`
	ThreadID        string      `json:"thread_id,omitempty"`
	Worktree        *Worktree   `json:"worktree,omitempty"`
	Transcript      *Transcript `json:"transcript,omitempty"`

	// PanePID and ServerPID identify the observed pane to in-process callers
	// that must find the lane a node-attested binding names. They never
	// serialize.
	PanePID, ServerPID int32 `json:"-"`
	// HarnessPIDs are the processes of the pane that make up the harness the
	// thread was observed from: the first recognized harness and its
	// same-kind descendants. Never serialized.
	HarnessPIDs []int32 `json:"-"`
	// PIDThreads is the session each of those processes was itself observed
	// holding, by its own argv or open files. A process absent from it names
	// none. Never serialized.
	PIDThreads map[int32]string `json:"-"`
}

type Report struct {
	Panes       []Pane   `json:"panes"`
	Capacity    Capacity `json:"capacity"`
	Unavailable []string `json:"unavailable,omitempty"` // finite component names, never errors.
	Truncated   bool     `json:"truncated"`
}

// Declarations maps currently verified holder/child PIDs to declared names.
// This is only an observation, never authority to attach, adopt or signal.
type Deps struct {
	UID          int32
	Panes        func(context.Context) ([]RawPane, error)
	Processes    func(context.Context) ([]Process, error)
	Argv         func(context.Context, Process) ([]string, error)
	ThreadID     func(context.Context, Process, string) (string, error)
	Declarations func(context.Context) (map[int32]string, error)
	Git          func(context.Context, string) (*Worktree, error)
	Capacity     func(context.Context) (Capacity, error)
	// Transcript summarizes one lane's harness conversation. Nil leaves every
	// pane without a transcript object. The result is scrubbed again on
	// encode, but the implementation owns reading nothing but that session.
	Transcript func(ctx context.Context, harness, threadID string) (Transcript, error)
}

type Collector struct{ Deps Deps }

var uuid = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var gitHead = regexp.MustCompile(`^([0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)
var nativeClaudeVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:[-+][a-z0-9.-]+)?$`)

// opencodeSession is opencode's SessionID: "ses_" and a mixed case identifier.
// It is not a UUID and is never case folded.
var opencodeSession = regexp.MustCompile(`^ses_[0-9A-Za-z]{16,40}$`)

// TranscriptHarness reports whether a lane of this harness can have its
// conversation read from a local transcript: a file for most harnesses, a
// SQLite database for opencode.
func TranscriptHarness(harness string) bool {
	return harness == "claude" || harness == "codex" || harness == "qwen" || harness == "opencode" || harness == "pi"
}

// argvOnlyHarness reports whether a harness's session can only be named by its
// command line: opencode keeps every session in one database and pi holds no
// session file open between writes, so their descriptors name no session.
func argvOnlyHarness(harness string) bool { return harness == "opencode" || harness == "pi" }

// NormalizeThreadID returns the canonical form of a harness thread id, or ""
// when it is not a well formed id for that harness. UUID harnesses fold to
// lower case. An opencode id is case sensitive and is returned as it is.
func NormalizeThreadID(harness, id string) string {
	if harness == "opencode" {
		if opencodeSession.MatchString(id) {
			return id
		}
		return ""
	}
	if uuid.MatchString(id) {
		return strings.ToLower(id)
	}
	return ""
}

// Detect recognizes the invoked program, not arbitrary prose mentioning one.
// Node-based launchers are recognized only at argv[1]. No prompt text returns.
func Detect(argv []string) (string, string) {
	if len(argv) == 0 {
		return "other", ""
	}
	index := 0
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(argv[index])), ".exe")
	// The native installer runs a versioned executable directly. Its basename
	// is a version rather than "claude", so recognize only the installer's
	// exact directory shape. A transcript descriptor still supplies the ID.
	path := filepath.ToSlash(argv[index])
	if strings.Contains(path, "/.local/share/claude/versions/") && nativeClaudeVersion.MatchString(base) {
		base = "claude"
	}
	if (base == "node" || base == "nodejs") && len(argv) > 1 {
		index++
		base = strings.TrimSuffix(strings.ToLower(filepath.Base(argv[index])), ".js")
		if strings.Contains(filepath.ToSlash(argv[index]), "/@anthropic-ai/claude-code/") && base == "cli" {
			base = "claude"
		}
		if strings.Contains(filepath.ToSlash(argv[index]), "/@qwen-code/qwen-code/") && base == "cli" {
			base = "qwen"
		}
		// pi's package launcher is dist/bundle/cli.js. Only that script of that
		// package is the harness.
		// A node script that merely shares the name is not the harness.
		if strings.Contains(filepath.ToSlash(argv[index]), "/@earendil-works/pi-coding-agent/") && base == "cli" {
			base = "pi"
		} else if base == "pi" {
			base = "other"
		}
		// The npm package's launcher is a node script named opencode. Any
		// other node script that happens to share the name is not the harness.
		if base == "opencode" && !strings.Contains(filepath.ToSlash(argv[index]), "/opencode-ai/") {
			base = "other"
		}
	}
	if base != "codex" && base != "claude" && base != "qwen" && base != "opencode" && base != "pi" && base != "ace" {
		return "other", ""
	}
	if base == "pi" {
		return base, piThread(argv[index+1:])
	}
	thread := ""
	forked := false
	for i := index + 1; i < len(argv); i++ {
		arg := argv[i]
		if base == "codex" && (arg == "resume" || arg == "fork") && i+1 < len(argv) && uuid.MatchString(argv[i+1]) {
			thread = argv[i+1]
			break
		}
		if base == "qwen" {
			// yargs accepts both --fork-session and --forkSession, so option names
			// are compared in kebab case. --resume <id> with --fork-session
			// continues into a NEW session: the id on the command line is the
			// parent and must not be returned. Any value on the fork flag counts.
			name, value, hasValue := strings.Cut(arg, "=")
			name = qwenOptionName(name)
			if name == "--fork-session" {
				forked = true
			}
			for _, option := range []string{"--resume", "-r", "--session-id"} {
				if name != option {
					continue
				}
				if hasValue && uuid.MatchString(value) {
					thread = value
				}
				if !hasValue && i+1 < len(argv) && uuid.MatchString(argv[i+1]) {
					thread = argv[i+1]
				}
			}
		}
		if base == "opencode" {
			// --session/-s names the session to open. --fork continues into a NEW
			// session, so the id on argv is the parent and nothing is bound. The
			// option parser (yargs) is case sensitive and has no camelCase form
			// of these names. --continue, which opens the newest session, names
			// no id and binds nothing.
			name, value, hasValue := strings.Cut(arg, "=")
			if name == "--fork" || name == "--no-fork" {
				forked = true
			}
			if name == "--session" || name == "-s" {
				if hasValue && opencodeSession.MatchString(value) {
					thread = value
				}
				if !hasValue && i+1 < len(argv) && opencodeSession.MatchString(argv[i+1]) {
					thread = argv[i+1]
				}
			}
		}
		if base == "claude" {
			// --fork-session makes a resume continue into a NEW session, so the id
			// on argv is the parent, which may belong to another live pane. Claude
			// Code's parser (commander) is case-sensitive and does not accept a
			// camelCase spelling. A value after the flag is not valid for it, but a
			// lane that carried one still binds nothing rather than the parent.
			if arg == "--fork-session" || strings.HasPrefix(arg, "--fork-session=") {
				forked = true
			}
			for _, option := range []string{"--resume", "-r", "--session-id"} {
				if arg == option && i+1 < len(argv) && uuid.MatchString(argv[i+1]) {
					thread = argv[i+1]
				}
				// commander reads "-r=<id>" as the value "=<id>", never as <id>, so
				// the short option has no "=" form to bind.
				if option == "-r" {
					continue
				}
				if value, ok := strings.CutPrefix(arg, option+"="); ok && uuid.MatchString(value) {
					thread = value
				}
			}
		}
	}
	if forked {
		thread = ""
	}
	return base, thread
}

// piSession is a pi session id as pi's own default generator writes it: a
// lowercase UUID. A custom id (--session-id accepts any alphanumeric name) is
// not bound, and neither is an id prefix, which pi also accepts.
var piSession = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// piValueOptions are the pi options that take the next argument as their value
// (src/cli/args.ts). The next argument is skipped, so a value that happens to
// read like an option, such as the text after --system-prompt, is never taken
// for one.
var piValueOptions = map[string]bool{
	"--provider": true, "--model": true, "--api-key": true, "--system-prompt": true,
	"--append-system-prompt": true, "--name": true, "-n": true, "--models": true,
	"--tools": true, "-t": true, "--exclude-tools": true, "-xt": true, "--thinking": true,
	"--export": true, "--extension": true, "-e": true, "--skill": true,
	"--prompt-template": true, "--theme": true, "--use-theme": true, "--mode": true,
	"--tui-mode": true, "--agent-dir": true,
}

// piThread returns the session pi was started on, from its arguments, or "".
// pi's parser takes an option value only as the next argument (there is no
// "--session=<id>" form: it is an unknown extension flag), ends options at
// "--", and lets the last --session or --session-id win. The id is bound only
// when it is a full lowercase UUID and nothing in the line makes it a parent or
// moves the store:
//
//   - --fork continues into a NEW session, so the id is the parent;
//   - --continue and --resume name no session, and --no-session keeps none;
//   - --session and --session-id together, or either with --continue or
//     --resume, is an error in pi;
//   - --agent-dir and --session-dir read another store than the one the
//     reader opens. pi removes --agent-dir and its value from the line before
//     it parses anything else, so the value after an option such as --model
//     can be a later word; an --agent-dir anywhere in the line, in any
//     spelling, binds nothing rather than guessing that shift;
//   - a bare word first is either a pi subcommand (install, remove and the
//     like, which open no session) or a message; neither is told apart here,
//     so it binds nothing. A message after the options is unaffected.
//
// A --session id that exists only under another working directory is offered
// as a fork at a prompt, and a session can be switched inside the program
// (/resume, /new, /fork). Neither is visible here, so a bound id can name the
// parent of the live session.
func piThread(args []string) string {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") && !strings.HasPrefix(args[0], "@") {
		return ""
	}
	for _, arg := range args {
		if arg == "--agent-dir" || strings.HasPrefix(arg, "--agent-dir=") {
			return ""
		}
	}
	var session, sessionID string
	var haveSession, haveSessionID, refuse bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			i = len(args)
		case arg == "--session":
			haveSession = true
			session = ""
			if i+1 < len(args) {
				i++
				session = args[i]
			}
		case arg == "--session-id":
			haveSessionID = true
			sessionID = ""
			if i+1 < len(args) {
				i++
				sessionID = args[i]
			}
		case arg == "--fork" || arg == "--session-dir" || arg == "--no-session" ||
			arg == "--continue" || arg == "-c" || arg == "--resume" || arg == "-r":
			refuse = true
			if (arg == "--fork" || arg == "--session-dir") && i+1 < len(args) {
				i++
			}
		case arg == "--print" || arg == "-p":
			// An optional message follows unless it looks like an option.
			if i+1 < len(args) {
				next := args[i+1]
				if !strings.HasPrefix(next, "@") && (!strings.HasPrefix(next, "-") || strings.HasPrefix(next, "---")) {
					i++
				}
			}
		case arg == "--list-models":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && !strings.HasPrefix(args[i+1], "@") {
				i++
			}
		case piValueOptions[arg]:
			if i+1 < len(args) {
				i++
			}
		case strings.HasPrefix(arg, "--") && !strings.Contains(arg, "="):
			// An unknown option (possibly an extension's) takes the next
			// argument unless that looks like an option or a file.
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && !strings.HasPrefix(args[i+1], "@") {
				i++
			}
		}
	}
	if refuse || (haveSession && haveSessionID) {
		return ""
	}
	if haveSession && piSession.MatchString(session) {
		return session
	}
	if haveSessionID && piSession.MatchString(sessionID) {
		return sessionID
	}
	return ""
}

// qwenOptionName returns a long option name in kebab case, the spelling Qwen
// Code's argument parser also accepts in camelCase (--forkSession). Anything
// that is not a long option is returned unchanged.
func qwenOptionName(arg string) string {
	if !strings.HasPrefix(arg, "--") {
		return arg
	}
	var b strings.Builder
	for _, r := range arg[2:] {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('-')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return "--" + b.String()
}

func argvSecrets(argv []string) []string {
	harness, _ := Detect(argv)
	var result []string
	for i, arg := range argv {
		if key, value, ok := strings.Cut(arg, "="); ok && redact.IsSensitiveName(key) && key != "--session-id" && !opencodeSessionArg(key, value) && value != "" {
			result = append(result, value)
		}
		if strings.HasPrefix(arg, "-") && redact.IsSensitiveName(arg) && arg != "--session-id" && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") && !sessionIDArg(harness, arg, argv[i+1]) {
			result = append(result, argv[i+1])
		}
	}
	return result
}

// opencodeSessionArg reports whether an option and value are opencode's session
// flag holding an exact session id. Like --session-id, that value is an
// identifier the inventory reports, not a credential; any other value after
// --session is still scrubbed.
func opencodeSessionArg(option, value string) bool {
	return (option == "--session" || option == "-s") && opencodeSession.MatchString(value)
}

// sessionIDArg reports whether an option and its separate value are a session
// flag holding an exact session id: opencode's, or, only when the detected
// harness is pi, pi's --session with a lowercase UUID. Such a value is an
// identifier the inventory reports, not a credential. pi has no
// "--session=<id>" form, so that spelling is never exempt for pi, and another
// program's --session value is scrubbed whatever it looks like.
func sessionIDArg(harness, option, value string) bool {
	return opencodeSessionArg(option, value) || (harness == "pi" && option == "--session" && piSession.MatchString(value))
}

func clean(text string, secrets []string) string {
	text = memory.RedactSensitiveText(text, secrets...)
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
	text = memory.RedactSensitiveText(text)
	if len(trust.CheckSecrets("", text)) > 0 {
		return "[REDACTED]"
	}
	if strings.Contains(text, "://") {
		return "[OMITTED: URL]"
	}
	if len(text) > 4096 {
		return "[OMITTED: field limit]"
	}
	return text
}

// Collect never echoes a probe error, argv, status filename, environment or URL.
// Partial observations are marked unavailable rather than silently empty.
func (c Collector) Collect(ctx context.Context) (Report, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	d := c.Deps
	r := Report{Panes: []Pane{}}
	if ctx.Err() != nil || d.UID < 0 || d.Panes == nil || d.Processes == nil || d.Argv == nil {
		return r, ErrUnavailable
	}
	panes, err := d.Panes(ctx)
	if err != nil {
		return r, ErrUnavailable
	}
	procs, err := d.Processes(ctx)
	if err != nil {
		r.Unavailable = append(r.Unavailable, "processes")
	}
	if len(procs) > MaxProcesses {
		procs = procs[:MaxProcesses]
		r.Truncated = true
	}
	byPID := map[int32]Process{}
	children := map[int32][]int32{}
	for _, p := range procs {
		if p.UID == d.UID && p.PID > 0 {
			byPID[p.PID] = p
			children[p.Parent] = append(children[p.Parent], p.PID)
		}
	}
	for _, ids := range children {
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	}
	blocked := map[int32]bool{}
	// The serving process can itself live below an operator pane. Never walk
	// into it: its bare PTY children need not have a separate tmux pane/marker.
	blockedQueue := []int32{int32(os.Getpid())}
	for _, pane := range panes {
		if pane.Terminal {
			blockedQueue = append(blockedQueue, pane.PID)
			r.Unavailable = append(r.Unavailable, "terminal_scope")
		}
	}
	for len(blockedQueue) > 0 {
		pid := blockedQueue[0]
		blockedQueue = blockedQueue[1:]
		if blocked[pid] {
			continue
		}
		blocked[pid] = true
		blockedQueue = append(blockedQueue, children[pid]...)
	}
	// All terminal roots must be blocked before the display-window cap.
	if len(panes) > MaxPanes {
		panes = panes[:MaxPanes]
		r.Truncated = true
	}
	declarations := map[int32]string{}
	if d.Declarations != nil {
		declarations, err = d.Declarations(ctx)
	} else {
		err = ErrUnavailable
	}
	if err != nil {
		r.Unavailable = append(r.Unavailable, "declarations")
	}
	if d.Capacity != nil {
		r.Capacity, err = d.Capacity(ctx)
	} else {
		err = ErrUnavailable
	}
	if err != nil {
		r.Unavailable = append(r.Unavailable, "capacity")
	}
	var secrets []string
	allArgBytes, secretBytes := 0, 0
	argvCache := map[int32][]string{}
	gitCache := map[string]*Worktree{}
	fdProcesses := 0
	for _, raw := range panes {
		if ctx.Err() != nil {
			return Report{}, ErrUnavailable
		}
		if raw.Terminal || blocked[raw.PID] {
			continue
		}
		p := Pane{Session: raw.Session, Window: raw.Window, Target: raw.Target, Command: filepath.Base(raw.Command), Cwd: raw.Cwd, Harness: "other",
			PanePID: raw.PID, ServerPID: raw.ServerPID}
		root, own := byPID[raw.PID]
		if !own || raw.ServerPID <= 0 || root.Parent != raw.ServerPID || raw.TTY == "" || root.TTY != raw.TTY {
			r.Unavailable = append(r.Unavailable, "pane_process")
			continue
		}
		if root.StartedAt > 0 {
			value := root.StartedAt
			p.StartedAt = &value
		}
		queue := []int32{raw.PID}
		seen := map[int32]bool{}
		harnessTree := map[int32]bool{}
		fdThreads := map[string]bool{}
		fdFailed := false
		var rootHarness int32
		pidThreads := map[int32]string{}
		for len(queue) > 0 {
			if ctx.Err() != nil {
				return Report{}, ErrUnavailable
			}
			pid := queue[0]
			queue = queue[1:]
			observed, present := byPID[pid]
			if seen[pid] || blocked[pid] || !present || observed.TTY != raw.TTY {
				continue
			}
			seen[pid] = true
			if name := declarations[pid]; name != "" {
				p.DeclaredSession = name
			}
			args, cached := argvCache[pid]
			if !cached {
				args, err = d.Argv(ctx, observed)
				total := 0
				for _, arg := range args {
					total += len(arg)
				}
				allArgBytes += total
				if allArgBytes > maxAllArgBytes {
					return Report{}, ErrUnavailable
				}
				if err != nil || len(args) > 256 || total > MaxArgBytes {
					args = nil
					r.Unavailable = append(r.Unavailable, "argv")
				}
				argvCache[pid] = args
				for _, value := range argvSecrets(args) {
					secretBytes += len(value)
					if secretBytes > maxSecretBytes {
						return Report{}, ErrUnavailable
					}
					secrets = append(secrets, value)
				}
			}
			harness, thread := Detect(args)
			if harness != "other" && p.Harness == "other" {
				p.Harness, p.ThreadID = harness, thread
				harnessTree[pid] = true
				rootHarness = pid
			} else if harnessTree[observed.Parent] && (harness == "other" || harness == p.Harness) {
				harnessTree[pid] = true
			}
			supported := TranscriptHarness(p.Harness)
			if harnessTree[pid] && supported && harness == p.Harness && thread != "" {
				pidThreads[pid] = NormalizeThreadID(p.Harness, thread)
			}
			// A harness process nested under the first one is read for its own
			// session too, even when the first named its session on argv, so a
			// job bound to the nested process is not handed the outer one.
			nested := pid != rootHarness && pidThreads[pid] == ""
			// opencode holds one database for every session and pi keeps no
			// session file open, so their descriptors name no session: only
			// argv does.
			if d.ThreadID != nil && (p.ThreadID == "" || nested) && harnessTree[pid] && supported && !argvOnlyHarness(p.Harness) {
				fdProcesses++
				if fdProcesses > maxThreadProcesses {
					fdFailed = true
					r.Truncated = true
				} else {
					id, err := d.ThreadID(ctx, observed, p.Harness)
					if err != nil || (id != "" && NormalizeThreadID(p.Harness, id) == "") {
						if p.ThreadID == "" {
							fdFailed = true
						}
					} else if id != "" {
						pidThreads[pid] = NormalizeThreadID(p.Harness, id)
						if p.ThreadID == "" {
							fdThreads[NormalizeThreadID(p.Harness, id)] = true
						}
					}
				}
			}
			queue = append(queue, children[pid]...)
		}
		for pid := range harnessTree {
			p.HarnessPIDs = append(p.HarnessPIDs, pid)
		}
		sort.Slice(p.HarnessPIDs, func(i, j int) bool { return p.HarnessPIDs[i] < p.HarnessPIDs[j] })
		if len(pidThreads) > 0 {
			p.PIDThreads = pidThreads
		}
		if p.ThreadID == "" {
			if fdFailed || len(fdThreads) > 1 {
				r.Unavailable = append(r.Unavailable, "thread_fds")
			} else {
				for id := range fdThreads {
					p.ThreadID = id
				}
			}
		}
		// A declared holder can be an ancestor of the pane's shell.
		for pid, depth := raw.PID, 0; pid > 0 && depth < MaxProcesses; depth++ {
			parent, ok := byPID[pid]
			if !ok || blocked[pid] || parent.TTY != raw.TTY {
				break
			}
			if name := declarations[pid]; name != "" {
				p.DeclaredSession = name
				break
			}
			if parent.Parent == pid {
				break
			}
			pid = parent.Parent
		}
		if d.Git != nil && filepath.IsAbs(raw.Cwd) {
			work, cached := gitCache[raw.Cwd]
			if !cached {
				work, err = d.Git(ctx, raw.Cwd)
				if err != nil {
					r.Unavailable = append(r.Unavailable, "git")
				}
				gitCache[raw.Cwd] = work
			}
			if work != nil {
				copy := *work
				copy.Remotes = append([]string{}, work.Remotes...)
				p.Worktree = &copy
			}
		}
		r.Panes = append(r.Panes, p)
	}
	if d.Transcript != nil {
		summarized := 0
		for i := range r.Panes {
			p := &r.Panes[i]
			if !TranscriptHarness(p.Harness) || NormalizeThreadID(p.Harness, p.ThreadID) == "" {
				continue
			}
			if ctx.Err() != nil {
				return Report{}, ErrUnavailable
			}
			if summarized >= MaxTranscriptLanes {
				p.Transcript = &Transcript{}
				r.Truncated = true
				continue
			}
			summarized++
			info, err := d.Transcript(ctx, p.Harness, NormalizeThreadID(p.Harness, p.ThreadID))
			if err != nil {
				p.Transcript = &Transcript{}
				continue
			}
			info.Available = true
			p.Transcript = &info
		}
	}
	// Redact after all argv are observed, so a secret found in a later pane
	// also scrubs an earlier pane's cwd/branch/name. Never serialize the cache.
	for i := range r.Panes {
		p := &r.Panes[i]
		p.Session = clean(p.Session, secrets)
		p.Window = clean(p.Window, secrets)
		p.Target = clean(p.Target, secrets)
		p.Command = clean(p.Command, secrets)
		p.Cwd = clean(p.Cwd, secrets)
		p.DeclaredSession = clean(p.DeclaredSession, secrets)
		p.ThreadID = clean(p.ThreadID, secrets)
		if p.Worktree != nil {
			w := p.Worktree
			w.Path = clean(w.Path, secrets)
			w.Branch = clean(w.Branch, secrets)
			w.Head = clean(w.Head, secrets)
			for j := range w.Remotes {
				w.Remotes[j] = clean(w.Remotes[j], secrets)
			}
		}
	}
	sort.Strings(r.Unavailable)
	r.Unavailable = unique(r.Unavailable)
	return r, nil
}

func unique(values []string) []string {
	out := values[:0]
	for _, s := range values {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}

// Encode is shared by CLI and job publication. Remove complete rows rather
// than slicing JSON; every successfully published document stays <=64 KiB.
func Encode(r Report) ([]byte, error) {
	// Optional capacity observations fail to unknown, never reject the report.
	for _, value := range []**float64{&r.Capacity.Load1, &r.Capacity.Load5} {
		if *value != nil && (math.IsNaN(**value) || math.IsInf(**value, 0) || **value < 0) {
			*value = nil
			r.Unavailable = append(append([]string{}, r.Unavailable...), "capacity")
		}
	}
	if r.Capacity.NCPU < 0 {
		r.Capacity.NCPU = 0
	}
	components := []string{}
	for _, component := range r.Unavailable {
		switch component {
		case "processes", "declarations", "capacity", "pane_process", "argv", "git", "terminal_scope", "thread_fds":
			components = append(components, component)
		}
	}
	sort.Strings(components)
	r.Unavailable = unique(components)
	// Defense in depth at both publication boundaries, including a future
	// collector implementation. Do not mutate the caller's cached snapshot.
	r.Panes = append([]Pane{}, r.Panes...)
	if len(r.Panes) > MaxPanes {
		r.Panes = r.Panes[:MaxPanes]
		r.Truncated = true
	}
	for i := range r.Panes {
		p := &r.Panes[i]
		p.Session = clean(p.Session, nil)
		p.Window = clean(p.Window, nil)
		p.Target = clean(p.Target, nil)
		p.Command = clean(p.Command, nil)
		p.Cwd = clean(p.Cwd, nil)
		p.DeclaredSession = clean(p.DeclaredSession, nil)
		if p.Harness != "codex" && p.Harness != "claude" && p.Harness != "qwen" && p.Harness != "opencode" && p.Harness != "pi" && p.Harness != "ace" {
			p.Harness = "other"
		}
		if NormalizeThreadID(p.Harness, p.ThreadID) == "" {
			p.ThreadID = ""
		}
		p.Transcript = cleanTranscript(p.Harness, p.ThreadID, p.Transcript)
		if p.Worktree != nil {
			w := *p.Worktree
			w.Path = clean(w.Path, nil)
			w.Branch = clean(w.Branch, nil)
			if !gitHead.MatchString(w.Head) {
				w.Head = ""
				r.Unavailable = append(r.Unavailable, "git")
			}
			remotes := w.Remotes
			if len(remotes) > maxRemotes {
				remotes = remotes[:maxRemotes]
				r.Truncated = true
			}
			w.Remotes = []string{}
			for _, name := range remotes {
				if len(name) > maxRemoteBytes {
					r.Truncated = true
					continue
				}
				w.Remotes = append(w.Remotes, clean(name, nil))
			}
			p.Worktree = &w
		}
	}
	sort.Strings(r.Unavailable)
	r.Unavailable = unique(r.Unavailable)
	for {
		raw, err := json.Marshal(r)
		if err != nil {
			return nil, ErrUnavailable
		}
		if len(raw)+1 <= MaxBytes {
			return raw, nil
		}
		if len(r.Panes) == 0 {
			return nil, ErrUnavailable
		}
		// Digests are the only free text a transcript summary adds. Shed them
		// before any lane row.
		if dropDigests(r.Panes) {
			r.Truncated = true
			continue
		}
		// JSON escaping can expand a single row up to sixfold. Shed the
		// largest encoded row first, not every healthy row following it.
		largest, largestBytes := 0, 0
		for i, pane := range r.Panes {
			encoded, err := json.Marshal(pane)
			if err != nil {
				return nil, ErrUnavailable
			}
			if len(encoded) > largestBytes {
				largest, largestBytes = i, len(encoded)
			}
		}
		r.Panes = append(r.Panes[:largest], r.Panes[largest+1:]...)
		r.Truncated = true
	}
}

var adapterVersionPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,30}/[0-9]{1,6}$`)

// cleanTranscript returns a copy that is safe to publish: present only for a
// lane with a supported harness and a thread, a digest scrubbed again and cut
// to MaxDigestRunes, and every other field a closed shape.
func cleanTranscript(harness, thread string, in *Transcript) *Transcript {
	if in == nil || !TranscriptHarness(harness) || thread == "" {
		return nil
	}
	if !in.Available {
		return &Transcript{}
	}
	out := Transcript{Available: true, Turns: in.Turns, TurnsExact: in.TurnsExact, Bytes: in.Bytes, Digest: cleanDigest(in.Digest)}
	if out.Turns < 0 {
		out.Turns = 0
	}
	if out.Bytes < 0 {
		out.Bytes = 0
	}
	if _, err := time.Parse(time.RFC3339, in.LastTurnAt); err == nil && len(in.LastTurnAt) <= 40 {
		out.LastTurnAt = in.LastTurnAt
	}
	if adapterVersionPattern.MatchString(in.AdapterVersion) {
		out.AdapterVersion = in.AdapterVersion
	}
	return &out
}

// cleanDigest scrubs credentials and control characters, then cuts to
// MaxDigestRunes on a rune boundary. Unlike clean it keeps URLs, which are
// ordinary conversation text.
func cleanDigest(text string) string {
	text = redact.Text(memory.RedactSensitiveText(text))
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return ' '
		}
		return r
	}, text)
	if len(trust.CheckSecrets("", text)) > 0 {
		return "[REDACTED]"
	}
	if runes := []rune(text); len(runes) > MaxDigestRunes {
		text = string(runes[:MaxDigestRunes])
	}
	return strings.TrimSpace(text)
}

func dropDigests(panes []Pane) bool {
	dropped := false
	for i := range panes {
		if t := panes[i].Transcript; t != nil && t.Digest != "" {
			copy := *t
			copy.Digest = ""
			panes[i].Transcript = &copy
			dropped = true
		}
	}
	return dropped
}
