package lanerun

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/trust"
)

// alwaysProtected are paths no profile can unprotect: the repository's own
// control files and the runner's per-run directory.
var alwaysProtected = []string{"**/.git/**", "**/.gitmodules", "**/.gitattributes", LaneDirName + "/**"}

// LaneDirName is the run-private directory inside the checkout that carries the
// task, the instruction overlay and the harness's report. It is never part of
// the patch.
const LaneDirName = ".lane"

// GateKind names why the output gate refused something.
type GateKind string

const (
	GateProtectedPath GateKind = "protected_path"
	GatePatchTooLarge GateKind = "patch_too_large"
	GateTooManyFiles  GateKind = "too_many_files"
	GateSecret        GateKind = "secret"
	GatePublicDetail  GateKind = "public_detail"
	GateSpecialFile   GateKind = "special_file"
	GateBinaryChange  GateKind = "binary_change"
	GateModeChange    GateKind = "mode_change"
	GateInvalidPath   GateKind = "invalid_path"
	GateReportTooBig  GateKind = "report_too_large"
	GatePatchUnread   GateKind = "patch_unparseable"
)

// GateFinding is one refusal. It names a kind, a repository-relative path and a
// line, never the text that matched, so a finding is safe to store and print.
type GateFinding struct {
	Kind GateKind `json:"kind"`
	Path string   `json:"path,omitempty"`
	Line int      `json:"line,omitempty"`
}

// GateConfig is everything the output gate needs.
type GateConfig struct {
	ProtectedPaths  []string
	MaxPatchBytes   int64
	MaxChangedFiles int
	MaxReportBytes  int64
	// Literals are exact strings that must not appear in published text: the
	// runner's own host name, user name and home directory, and the stand-in
	// key the harness was given.
	Literals []string
}

// ChangedFile is one file touched by a patch.
type ChangedFile struct {
	Path    string
	OldMode string
	NewMode string
	Binary  bool
}

// AddedLine is one added line of a patch.
type AddedLine struct {
	Path string
	Line int
	Text string
}

// PatchFacts is a patch reduced to what the gate reads.
type PatchFacts struct {
	Size    int64
	Files   []ChangedFile
	Added   []AddedLine
	Invalid bool // the diff text could not be parsed to the end
}

var publicDetailPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_])(?:/home/[^/\s"'` + "`" + `]+|/Users/[^/\s"'` + "`" + `]+|/root(?:/|\b)|[A-Za-z]:\\Users\\[^\\\s]+)`),
	regexp.MustCompile(`\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}|100\.(?:6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.\d{1,3}\.\d{1,3})\b`),
	regexp.MustCompile(`(?i)\b[a-z0-9][a-z0-9-]*\.(?:internal|local|lan|corp|home\.arpa)\b`),
	regexp.MustCompile(`(?i)\b[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}\b`),
}

var exampleEmail = regexp.MustCompile(`(?i)@(?:[a-z0-9-]+\.)*(?:example\.(?:com|org|net)|invalid|test)\b`)

// EvaluateGate decides whether a patch and a report may be published. It
// covers the protected paths, the size and file-count caps, secrets and public
// detail patterns on every added line and on the whole report. An empty result
// means the output may be published.
func EvaluateGate(cfg GateConfig, p PatchFacts, report []byte) []GateFinding {
	var out []GateFinding
	if p.Invalid {
		out = append(out, GateFinding{Kind: GatePatchUnread})
	}
	if cfg.MaxPatchBytes > 0 && p.Size > cfg.MaxPatchBytes {
		out = append(out, GateFinding{Kind: GatePatchTooLarge})
	}
	if cfg.MaxChangedFiles > 0 && len(p.Files) > cfg.MaxChangedFiles {
		out = append(out, GateFinding{Kind: GateTooManyFiles})
	}
	patterns := append(append([]string(nil), alwaysProtected...), cfg.ProtectedPaths...)
	for _, f := range p.Files {
		if !cleanRelPath(f.Path) {
			out = append(out, GateFinding{Kind: GateInvalidPath})
			continue
		}
		// A file name is published text too: one that carries a host detail is
		// refused, and is never echoed into a finding.
		shown := f.Path
		if len(scanText(cfg.Literals, f.Path, "", 0)) > 0 {
			out = append(out, GateFinding{Kind: GatePublicDetail})
			shown = "(redacted)"
		}
		if matchesProtected(patterns, f.Path) {
			out = append(out, GateFinding{Kind: GateProtectedPath, Path: shown})
		}
		if specialMode(f.OldMode) || specialMode(f.NewMode) {
			out = append(out, GateFinding{Kind: GateSpecialFile, Path: shown})
		}
		// A file that becomes executable is a change the patch hides in a mode line.
		if f.NewMode == "100755" && f.OldMode != "100755" {
			out = append(out, GateFinding{Kind: GateModeChange, Path: shown})
		}
		if f.Binary {
			out = append(out, GateFinding{Kind: GateBinaryChange, Path: shown})
		}
	}
	for _, l := range p.Added {
		shown := l.Path
		if len(scanText(cfg.Literals, l.Path, "", 0)) > 0 {
			shown = "(redacted)"
		}
		out = append(out, scanText(cfg.Literals, l.Text, shown, l.Line)...)
	}
	if cfg.MaxReportBytes > 0 && int64(len(report)) > cfg.MaxReportBytes {
		out = append(out, GateFinding{Kind: GateReportTooBig, Path: "REPORT.md"})
	} else {
		for i, line := range strings.Split(string(report), "\n") {
			out = append(out, scanText(cfg.Literals, line, "REPORT.md", i+1)...)
		}
	}
	return out
}

func specialMode(m string) bool { return m == "120000" || m == "160000" }

// scanText returns the secret and public-detail findings for one line. Each
// kind is reported at most once per line.
func scanText(literals []string, text, file string, line int) []GateFinding {
	if text == "" {
		return nil
	}
	var out []GateFinding
	secret := len(trust.CheckSecrets("", text)) > 0
	detail := false
	for _, lit := range literals {
		if len(lit) < 3 {
			continue
		}
		if containsToken(text, lit) {
			// A literal is either the stand-in key (a secret) or a host detail;
			// both are refused, and reporting it as public detail is enough.
			detail = true
		}
	}
	for _, re := range publicDetailPatterns {
		for _, m := range re.FindAllString(text, -1) {
			if strings.Contains(m, "@") && exampleEmail.MatchString(m) {
				continue
			}
			detail = true
		}
	}
	if secret {
		out = append(out, GateFinding{Kind: GateSecret, Path: file, Line: line})
	}
	if detail {
		out = append(out, GateFinding{Kind: GatePublicDetail, Path: file, Line: line})
	}
	return out
}

// cleanRelPath is true for a repository-relative, slash-separated path with no
// empty, dot or dot-dot segment and no control character.
func cleanRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") || strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// matchesProtected reports whether the path, or any parent directory of it,
// matches a pattern. Matching is per path segment and case-insensitive (a
// patch is applied on case-insensitive file systems too). A segment is matched
// with path.Match; a "**" segment matches zero or more segments.
func matchesProtected(patterns []string, p string) bool {
	segs := strings.Split(strings.ToLower(p), "/")
	for _, pat := range patterns {
		ps := strings.Split(strings.ToLower(pat), "/")
		for n := 1; n <= len(segs); n++ {
			if matchSegments(ps, segs[:n]) {
				return true
			}
		}
	}
	return false
}

func matchSegments(pat, segs []string) bool {
	if len(pat) == 0 {
		return len(segs) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(segs); i++ {
			if matchSegments(pat[1:], segs[i:]) {
				return true
			}
		}
		return false
	}
	if len(segs) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], segs[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(pat[1:], segs[1:])
}

// ParseDiff reduces a unified diff (git diff with -U<n>, no renames) and the
// per-file metadata to PatchFacts. meta supplies path, modes and the binary
// flag from git's NUL-delimited output, which is reliable for odd file names;
// the diff text is read only for added lines, using each hunk's own line
// counts so a content line that looks like a header cannot shift attribution.
func ParseDiff(diff []byte, meta []ChangedFile) PatchFacts {
	facts := PatchFacts{Size: int64(len(diff)), Files: meta}
	allowed := map[string]bool{}
	for _, f := range meta {
		allowed[f.Path] = true
	}
	lines := bytes.Split(diff, []byte("\n"))
	cur := ""
	for i := 0; i < len(lines); i++ {
		l := string(lines[i])
		switch {
		case strings.HasPrefix(l, "+++ "):
			cur = ""
			name := strings.TrimSuffix(strings.TrimPrefix(l, "+++ "), "\t")
			if name == "/dev/null" {
				continue
			}
			name, err := unquoteGitPath(name)
			if err != nil || !strings.HasPrefix(name, "b/") {
				facts.Invalid = true
				continue
			}
			cur = strings.TrimPrefix(name, "b/")
			if !allowed[cur] {
				facts.Invalid = true
			}
		case strings.HasPrefix(l, "@@ "):
			oldN, newN, err := hunkCounts(l)
			if err != nil || (cur == "" && newN > 0) {
				facts.Invalid = true
				continue
			}
			newLine := hunkNewStart(l)
			for oldN > 0 || newN > 0 {
				i++
				if i >= len(lines) {
					facts.Invalid = true
					return facts
				}
				h := string(lines[i])
				switch {
				case strings.HasPrefix(h, "\\"):
				case strings.HasPrefix(h, "+"):
					facts.Added = append(facts.Added, AddedLine{Path: cur, Line: newLine, Text: h[1:]})
					newLine++
					newN--
				case strings.HasPrefix(h, "-"):
					oldN--
				case strings.HasPrefix(h, " "):
					newLine++
					oldN--
					newN--
				default:
					facts.Invalid = true
					return facts
				}
			}
		}
	}
	return facts
}

var hunkRe = regexp.MustCompile(`^@@ -\d+(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

func hunkCounts(h string) (oldN, newN int, err error) {
	m := hunkRe.FindStringSubmatch(h)
	if m == nil {
		return 0, 0, errors.New("bad hunk header")
	}
	oldN, newN = 1, 1
	if m[1] != "" {
		oldN, _ = strconv.Atoi(m[1])
	}
	if m[3] != "" {
		newN, _ = strconv.Atoi(m[3])
	}
	return oldN, newN, nil
}

func hunkNewStart(h string) int {
	m := hunkRe.FindStringSubmatch(h)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[2])
	return n
}

// unquoteGitPath reverses git's C-style quoting of unusual paths.
func unquoteGitPath(s string) (string, error) {
	if !strings.HasPrefix(s, `"`) {
		return s, nil
	}
	u, err := strconv.Unquote(s)
	if err != nil {
		return "", fmt.Errorf("unquote: %w", err)
	}
	return u, nil
}

// HostLiterals returns this machine's host name, account name and home
// directory, so a patch or report that carries them is refused. Short values
// are left to EvaluateGate to ignore.
func HostLiterals() []string {
	var out []string
	if h, err := os.Hostname(); err == nil && h != "" {
		out = append(out, h)
	}
	if u, err := user.Current(); err == nil {
		if u.Username != "" {
			out = append(out, u.Username)
		}
		if u.HomeDir != "" {
			out = append(out, u.HomeDir)
		}
	}
	if h, err := platform.UserHomeDir(); err == nil && h != "" {
		out = append(out, h)
	}
	return out
}

// containsToken reports whether lit occurs in text not touching a word
// character on either side, so a short account name does not match inside an
// unrelated word.
func containsToken(text, lit string) bool {
	for from := 0; ; {
		i := strings.Index(text[from:], lit)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(lit)
		before := start == 0 || !isWordByte(text[start-1])
		after := end == len(text) || !isWordByte(text[end])
		if before && after {
			return true
		}
		from = start + 1
	}
}

func isWordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// RedactFindings makes findings that name a path (the ones the snapshot makes for
// files it refused to copy, whose names the harness chose) safe to store: a name
// that is not a clean relative path is dropped from the finding, and a name that
// carries a host detail or the stand-in key is never echoed; it is replaced by
// "(redacted)" and a public_detail finding is added, exactly as for the names in
// a patch.
func RedactFindings(literals []string, in []GateFinding) []GateFinding {
	out := make([]GateFinding, 0, len(in))
	for _, f := range in {
		if f.Path == "" {
			out = append(out, f)
			continue
		}
		if !cleanRelPath(f.Path) {
			f.Path = ""
			out = append(out, GateFinding{Kind: GateInvalidPath})
			continue
		}
		if len(scanText(literals, f.Path, "", 0)) > 0 {
			f.Path = "(redacted)"
			out = append(out, GateFinding{Kind: GatePublicDetail})
		}
		out = append(out, f)
	}
	return out
}
