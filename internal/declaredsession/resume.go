package declaredsession

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
)

// ErrResume refuses an unattended start that would open a picker, resume the
// wrong conversation, or silently begin a new one.
var ErrResume = errors.New("declared session cannot resume its own conversation unattended")

const (
	resumeUnpinned = "resume_unpinned"
	resumeMissing  = "resume_missing"
)

var conversationID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// resumeTarget reads the harness argv. target is the pinned conversation, empty
// when argv resumes nothing. pinned is false for a picker or "most recent"
// form. Only a directly named harness binary is parsed: a wrapper's own flags
// (sh -c) mean something else.
func resumeTarget(harness string, argv []string) (target string, pinned bool) {
	name := filepath.Base(argv[0])
	value := func(i int) string {
		if i < len(argv) && !strings.HasPrefix(argv[i], "-") {
			return argv[i]
		}
		return ""
	}
	switch {
	case harness == "claude-code" && name == "claude":
		for i, arg := range argv[1:] {
			switch {
			case arg == "--":
				return "", true
			case arg == "-c" || arg == "--continue":
				return "", false
			case arg == "-r" || arg == "--resume":
				target = value(i + 2)
				return target, target != ""
			case strings.HasPrefix(arg, "--resume="):
				target = strings.TrimPrefix(arg, "--resume=")
				return target, target != ""
			}
		}
	case harness == "codex" && name == "codex":
		for i, arg := range argv[1:] {
			if arg != "resume" {
				continue
			}
			rest := argv[i+2:]
			for _, later := range rest {
				if later == "--last" {
					return "", false
				}
			}
			for _, later := range rest {
				if conversationID.MatchString(later) {
					return later, true
				}
			}
			target = value(i + 2)
			return target, target != ""
		}
	}
	return "", true
}

// resumeRefusal returns the status reason that blocks an unattended start, or
// "". Both argvs must be pinned because the holder respawns with the restart
// form. Only the argv about to run needs its transcript, and only an id can be
// checked: a conversation title is left to the harness.
func (m *Manager) resumeRefusal(d Declaration, restart bool) string {
	target, pinned := resumeTarget(d.Harness, d.Command)
	if !pinned {
		return resumeUnpinned
	}
	if len(d.CommandRestart) != 0 {
		again, pinned := resumeTarget(d.Harness, d.CommandRestart)
		if !pinned {
			return resumeUnpinned
		}
		if restart {
			target = again
		}
	}
	if !conversationID.MatchString(target) {
		return ""
	}
	owner, _, err := holderEnvironment(m.store.uid)
	if err != nil {
		return ""
	}
	// The holder starts from this PATH, not from the calling worker's.
	essential := map[string]string{"PATH": holderBasePATH}
	// The harness reads its transcripts under the declared environment. If that
	// cannot be built, the launch itself reports why.
	spawn, err := m.store.BuildSpawn(d, restart, owner, essential)
	if err != nil {
		return ""
	}
	if !transcriptPresent(d.Harness, target, spawn.Env) {
		return resumeMissing
	}
	return ""
}

func transcriptPresent(harness, id string, env []string) bool {
	key, dir, pattern := "CLAUDE_CONFIG_DIR", ".claude", filepath.Join("projects", "*", id+".jsonl")
	if harness == "codex" {
		key, dir, pattern = "CODEX_HOME", ".codex", filepath.Join("sessions", "*", "*", "*", "rollout-*"+id+".jsonl*")
	}
	matches, err := filepath.Glob(filepath.Join(harnessRoot(env, key, dir), pattern))
	return err != nil || len(matches) != 0
}

// harnessRoot is where the harness keeps its state under the declared
// environment: the directory key names, else dir under HOME.
func harnessRoot(env []string, key, dir string) string {
	lookup := func(key string) string {
		for _, entry := range env {
			if value, found := strings.CutPrefix(entry, key+"="); found {
				return value
			}
		}
		return ""
	}
	if root := lookup(key); root != "" {
		return root
	}
	return filepath.Join(lookup("HOME"), dir)
}
