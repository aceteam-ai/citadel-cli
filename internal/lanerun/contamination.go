package lanerun

import (
	"bytes"
	"regexp"
)

// ContaminationKind names what a harness log scan matched. A finding is a kind
// and a line number, never the matched text, so it is safe to store.
type ContaminationKind string

const (
	ContamGitFetch     ContaminationKind = "git_fetch"
	ContamForgeURL     ContaminationKind = "forge_url"
	ContamHTTPFetch    ContaminationKind = "http_fetch"
	ContamPackageFetch ContaminationKind = "package_fetch"
	// ContamLogTruncated: the log was longer than the profile's log cap, so
	// the scan did not see all of it and cannot clear the run.
	ContamLogTruncated ContaminationKind = "log_truncated"
)

// ContaminationFinding is one match.
type ContaminationFinding struct {
	Kind ContaminationKind `json:"kind"`
	Line int               `json:"line,omitempty"`
}

const maxContaminationFindings = 200

const forgeHosts = `(?:github\.com|githubusercontent\.com|gitlab\.com|bitbucket\.org|codeberg\.org|gitea\.com|sr\.ht)`

var contaminationPatterns = []struct {
	kind ContaminationKind
	re   *regexp.Regexp
}{
	{ContamGitFetch, regexp.MustCompile(`(?i)\bgit\s+(?:-\S+\s+(?:[^-\s]\S*\s+)?)*(?:clone|fetch|pull|ls-remote|submodule\s+update|remote\s+add)\b`)},
	{ContamForgeURL, regexp.MustCompile(`(?i)(?:(?:https?|ssh|git)://[^\s"'<>/]*` + forgeHosts + `|git@` + forgeHosts + `:)`)},
	{ContamHTTPFetch, regexp.MustCompile(`(?i)(?:^|[\s;&|(` + "`" + `"'])(?:curl|wget)\s+\S`)},
	{ContamPackageFetch, regexp.MustCompile(`(?i)\b(?:go\s+(?:get|install|mod\s+(?:download|tidy))|pip3?\s+(?:install|download)|uv\s+(?:pip\s+(?:install|download)|add|sync|lock)|npm\s+(?:install|i|ci)|yarn\s+(?:add|install)|pnpm\s+(?:add|install)|cargo\s+(?:fetch|install|add)|gem\s+install|apt(?:-get)?\s+install)\b`)},
}

// ScanHarnessLog looks for fetch and clone commands and forge URLs in a
// harness log: the ways a model could pull the real fix instead of solving the
// task. truncated says the log was cut at the profile's log cap, which counts
// as a finding because the unseen rest cannot be cleared. The scan is a
// heuristic on text; it is a reason to distrust a run, not proof of one.
func ScanHarnessLog(log []byte, truncated bool) []ContaminationFinding {
	var out []ContaminationFinding
	add := func(f ContaminationFinding) bool {
		if len(out) >= maxContaminationFindings {
			return false
		}
		out = append(out, f)
		return true
	}
	line := 0
	for rest := log; len(rest) > 0; {
		var cur []byte
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			cur, rest = rest[:i], rest[i+1:]
		} else {
			cur, rest = rest, nil
		}
		line++
		for _, p := range contaminationPatterns {
			if p.re.Match(cur) && !add(ContaminationFinding{Kind: p.kind, Line: line}) {
				break
			}
		}
	}
	if truncated {
		out = append(out, ContaminationFinding{Kind: ContamLogTruncated})
	}
	return out
}
