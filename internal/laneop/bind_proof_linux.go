//go:build linux

package laneop

import (
	"context"
	"os"
	"strconv"
	"strings"
)

const maxPaneEnvironmentBytes = 65536

// NewBindProver pins the installed harness executables at worker startup.
// A proof starts at the Unix socket peer, walks to one tmux pane root and
// derives the lane label from that root's environment.
func NewBindProver(run Exec) func(context.Context, int) (BindFacts, error) {
	targets := map[string][]installedHarness{
		"codex": installedTargets("codex"), "claude-code": installedTargets("claude-code"),
	}
	return func(ctx context.Context, peerPID int) (BindFacts, error) {
		refuse := func() (BindFacts, error) { return BindFacts{}, ErrBindTicket }
		if peerPID <= 0 || run == nil || os.Getuid() == 0 || ctx.Err() != nil {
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
		var harnessType string
		var harnessPID int
		var harnessStart string
		for _, pid := range chain {
			if pid == panePID {
				break
			}
			matched := false
			for kind, candidates := range targets {
				for _, target := range candidates {
					if harnessProcessAt("/proc", pid, target, uid) {
						if matched && harnessType == kind {
							continue
						}
						if matched || harnessPID != 0 {
							return refuse()
						}
						matched = true
						harnessType, harnessPID, harnessStart = kind, pid, observed[pid].start
					}
				}
			}
		}
		if harnessPID == 0 || !processStartPattern.MatchString(harnessStart) {
			return refuse()
		}
		environ, ok := readBoundedFile("/proc/"+strconv.Itoa(panePID)+"/environ", maxPaneEnvironmentBytes)
		if !ok {
			return refuse()
		}
		label, labelOK := laneLabelFromEnviron(environ)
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
			TmuxServerPID: serverPID, HarnessType: harnessType,
			HarnessPID: strconv.Itoa(harnessPID), HarnessStart: harnessStart, Label: label,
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
