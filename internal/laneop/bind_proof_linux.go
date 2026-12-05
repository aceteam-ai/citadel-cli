//go:build linux

package laneop

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const maxPaneEnvironmentBytes = 65536

type harnessCandidate struct {
	pid    int
	kind   string
	script bool
}

func selectHarness(matches []harnessCandidate, observed map[int]procIdentity) (harnessCandidate, bool) {
	if len(matches) == 1 {
		return matches[0], true
	}
	if len(matches) != 2 || matches[0].kind != matches[1].kind ||
		matches[0].script || !matches[1].script || observed[matches[0].pid].parent != matches[1].pid {
		return harnessCandidate{}, false
	}
	// A pinned script wrapper directly launching a pinned native binary is
	// one harness. Two scripts, two binaries, or a separated pair are nested.
	return matches[0], true
}

func safePtraceScope(raw []byte) bool {
	scope, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	return err == nil && scope >= 1 && scope <= 3
}

func laneLabelAt(root string, pid int) (string, bool, bool) {
	f, err := os.Open(filepath.Join(root, strconv.Itoa(pid), "environ"))
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	environ, err := io.ReadAll(io.LimitReader(f, maxPaneEnvironmentBytes+1))
	if err != nil || len(environ) > maxPaneEnvironmentBytes {
		return "", true, false
	}
	label, valid := laneLabelFromEnviron(environ)
	return label, true, valid
}

func matchingLaneLabels(root string, panePID int, matches []harnessCandidate) (string, bool) {
	label, readable, valid := laneLabelAt(root, panePID)
	if !readable || !valid {
		return "", false
	}
	for _, match := range matches {
		harnessLabel, readable, valid := laneLabelAt(root, match.pid)
		if readable && (!valid || harnessLabel != label) {
			return "", false
		}
	}
	return label, true
}

// NewBindProver pins the installed harness executables at worker startup.
// A proof starts at the Unix socket peer, walks to one tmux pane root and
// derives the lane label from that root's environment.
func NewBindProver(run Exec) func(context.Context, int) (BindFacts, error) {
	return newBindProver(run, map[string][]installedHarness{
		"codex": installedTargets("codex"), "claude-code": installedTargets("claude-code"),
	})
}

// ptraceScopePath is the Yama setting a proof requires. Tests point it at a
// fixture; production never changes it.
var ptraceScopePath = "/proc/sys/kernel/yama/ptrace_scope"

func newBindProver(run Exec, targets map[string][]installedHarness) func(context.Context, int) (BindFacts, error) {
	return func(ctx context.Context, peerPID int) (BindFacts, error) {
		refuse := func() (BindFacts, error) { return BindFacts{}, ErrBindTicket }
		ptraceScope, scopeOK := readBoundedFile(ptraceScopePath, 8)
		if peerPID <= 0 || run == nil || os.Getuid() == 0 || ctx.Err() != nil ||
			!scopeOK || !safePtraceScope(ptraceScope) {
			return refuse()
		}
		uid := uint32(os.Getuid())
		observed := map[int]procIdentity{}
		chain := make([]int, 0, 32)
		for pid := peerPID; pid > 1 && len(chain) < 64; {
			if _, exists := observed[pid]; exists {
				return refuse()
			}
			owner, ownerOK := procOwner("/proc", pid)
			identity, identityOK := procIdentityAt(pid)
			if !ownerOK || owner != uid || !identityOK {
				return refuse()
			}
			observed[pid] = identity
			chain = append(chain, pid)
			pid = identity.parent
		}
		if len(chain) == 64 || len(chain) == 0 {
			return refuse()
		}
		listed, err := run(ctx, nil, "list-panes", "-a", "-F", "#{pane_id}|#{pane_pid}|#{session_id}")
		if err != nil || len(listed) > 65536 {
			return refuse()
		}
		var paneID, sessionID string
		var panePID int
		for _, line := range strings.Split(strings.TrimSpace(string(listed)), "\n") {
			fields := strings.Split(line, "|")
			if len(fields) != 3 || !PanePattern.MatchString(fields[0]) || !ValidPaneBinding(fields[1], fields[2]) {
				return refuse()
			}
			candidate, convErr := strconv.Atoi(fields[1])
			if convErr != nil {
				return refuse()
			}
			if _, inChain := observed[candidate]; inChain {
				if paneID != "" {
					return refuse()
				}
				paneID, panePID, sessionID = fields[0], candidate, fields[2]
			}
		}
		if paneID == "" {
			return refuse()
		}
		resolved, resolveErr := (&Service{Exec: run}).resolvePane(ctx, paneID)
		if resolveErr != nil || resolved.session != sessionID || resolved.dead {
			return refuse()
		}
		serverRaw, err := run(ctx, nil, "display-message", "-p", "#{pid}")
		if err != nil || len(serverRaw) > 24 {
			return refuse()
		}
		serverPID := strings.TrimSpace(string(serverRaw))
		if !panePIDExpr.MatchString(serverPID) {
			return refuse()
		}
		var matches []harnessCandidate
		// The scan covers the pane root itself: a pane started directly with
		// the harness (or a wrapper that exec'd it) has the harness as its
		// root. Anything above the root is outside the pane and never scanned.
		for _, pid := range chain {
			var candidate harnessCandidate
			for kind, candidates := range targets {
				for _, target := range candidates {
					if harnessProcessAt("/proc", pid, target, uid) {
						if candidate.kind != "" &&
							(candidate.kind != kind || candidate.script != (target.interpreter != "")) {
							return refuse()
						}
						candidate = harnessCandidate{pid: pid, kind: kind, script: target.interpreter != ""}
					}
				}
			}
			if candidate.kind != "" {
				matches = append(matches, candidate)
				if len(matches) > 2 {
					return refuse()
				}
			}
			if pid == panePID {
				break
			}
		}
		harness, selected := selectHarness(matches, observed)
		if !selected || !processStartPattern.MatchString(observed[harness.pid].start) {
			return refuse()
		}
		label, labelOK := matchingLaneLabels("/proc", panePID, matches)
		if !labelOK {
			return refuse()
		}
		for pid, identity := range observed {
			current, currentOK := procIdentityAt(pid)
			owner, ownerOK := procOwner("/proc", pid)
			if !currentOK || current != identity || !ownerOK || owner != uid {
				return refuse()
			}
		}
		if ctx.Err() != nil {
			return refuse()
		}
		if !(&Service{Exec: run}).matchesBinding(ctx, resolved, strconv.Itoa(panePID), sessionID) {
			return refuse()
		}
		facts := BindFacts{
			Pane: paneID, PanePID: strconv.Itoa(panePID), SessionID: sessionID,
			TmuxServerPID: serverPID, HarnessType: harness.kind,
			HarnessPID: strconv.Itoa(harness.pid), HarnessStart: observed[harness.pid].start, Label: label,
		}
		return facts, nil
	}
}

func laneLabelFromEnviron(environ []byte) (string, bool) {
	if len(environ) == 0 || len(environ) > maxPaneEnvironmentBytes || environ[len(environ)-1] != 0 {
		return "", false
	}
	label := ""
	seen := false
	for _, item := range strings.Split(string(environ[:len(environ)-1]), "\x00") {
		if strings.HasPrefix(item, "ACETEAM_SESSION_NAME=") {
			if seen {
				return "", false
			}
			seen = true
			label = strings.TrimPrefix(item, "ACETEAM_SESSION_NAME=")
		}
	}
	return label, LanePattern.MatchString(label)
}
