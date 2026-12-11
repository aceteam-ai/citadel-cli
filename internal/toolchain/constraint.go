package toolchain

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ErrConstraint reports a version constraint this package cannot parse.
var ErrConstraint = errors.New("toolchain version constraint refused")

// Version is the comparable subset of a tool's published version: three numeric
// components plus an optional prerelease label. A tool that reports "1.4" is
// normalized to 1.4.0, because that is what every constraint in a manifest
// means by it.
type Version struct {
	Major int
	Minor int
	Patch int
	Pre   string
}

func (v Version) String() string {
	out := strconv.Itoa(v.Major) + "." + strconv.Itoa(v.Minor) + "." + strconv.Itoa(v.Patch)
	if v.Pre != "" {
		out += "-" + v.Pre
	}
	return out
}

var versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
var prereleasePattern = regexp.MustCompile(`^[0-9A-Za-z.-]+$`)

// ParseVersion accepts the shapes tools actually print: "1.4", "1.4.2",
// "v2.0.1", "1.4.2-rc.1". It never guesses: anything else is refused, because
// an unparsable version reported as satisfied would be a false pass.
func ParseVersion(text string) (Version, error) {
	version, _, err := ParseVersionWidth(text)
	return version, err
}

// ParseVersionWidth also returns how many components the text named. A
// constraint written "1.4" therefore means "some 1.4.x", while "1.4.2" names a
// single version.
func ParseVersionWidth(text string) (Version, int, error) {
	trimmed := strings.TrimSpace(text)
	trimmed = strings.TrimPrefix(trimmed, "v")
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\n;/&|`$") {
		return Version{}, 0, fmt.Errorf("%w: %q", ErrConstraint, text)
	}
	core := trimmed
	pre := ""
	if index := strings.IndexByte(trimmed, '-'); index >= 0 {
		core, pre = trimmed[:index], trimmed[index+1:]
		if !prereleasePattern.MatchString(pre) {
			return Version{}, 0, fmt.Errorf("%w: %q", ErrConstraint, text)
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) > 3 {
		return Version{}, 0, fmt.Errorf("%w: %q", ErrConstraint, text)
	}
	var version Version
	for i, part := range parts {
		if !versionPattern.MatchString(part) {
			return Version{}, 0, fmt.Errorf("%w: %q", ErrConstraint, text)
		}
		number, err := strconv.Atoi(part)
		if err != nil || number > 1<<31-1 {
			return Version{}, 0, fmt.Errorf("%w: %q", ErrConstraint, text)
		}
		switch i {
		case 0:
			version.Major = number
		case 1:
			version.Minor = number
		case 2:
			version.Patch = number
		}
	}
	version.Pre = pre
	return version, len(parts), nil
}

// Compare orders two versions. A prerelease sorts below the same release, which
// is what makes ">=1.4" exclude "1.4.0-rc.1".
func (v Version) Compare(other Version) int {
	for _, pair := range [][2]int{{v.Major, other.Major}, {v.Minor, other.Minor}, {v.Patch, other.Patch}} {
		if pair[0] != pair[1] {
			if pair[0] < pair[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case v.Pre == "" && other.Pre != "":
		return 1
	case v.Pre != "" && other.Pre == "":
		return -1
	case v.Pre < other.Pre:
		return -1
	case v.Pre > other.Pre:
		return 1
	}
	return 0
}

type constraintTerm struct {
	operator string
	version  Version
	width    int
	any      bool
}

// Constraint is a conjunction of comparison terms, written comma-separated:
// ">=1.4, <2.0". Every term must hold.
type Constraint struct {
	terms []constraintTerm
	raw   string
}

var operators = []string{">=", "<=", "==", "!=", "=", "^", "~", ">", "<"}

// MaxConstraintBytes bounds one version constraint so a declaration cannot
// carry an unbounded string into the parser or a log line.
const MaxConstraintBytes = 64

// ParseConstraint accepts "*", "any", a version ("1.4" means some 1.4.x,
// "1.4.2" means exactly that), or one of =, ==, >=, <=, >, <, ^ (compatible
// within the first non-zero component) and ~ (same minor).
func ParseConstraint(text string) (Constraint, error) {
	if len(text) > MaxConstraintBytes {
		return Constraint{}, fmt.Errorf("%w: longer than %d bytes", ErrConstraint, MaxConstraintBytes)
	}
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return Constraint{}, fmt.Errorf("%w: contains a control character", ErrConstraint)
		}
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return Constraint{}, fmt.Errorf("%w: empty", ErrConstraint)
	}
	constraint := Constraint{raw: trimmed}
	for _, part := range strings.Split(trimmed, ",") {
		term := strings.TrimSpace(part)
		if term == "" {
			return Constraint{}, fmt.Errorf("%w: %q", ErrConstraint, text)
		}
		if term == "*" || strings.EqualFold(term, "any") {
			constraint.terms = append(constraint.terms, constraintTerm{any: true})
			continue
		}
		operator := ""
		for _, candidate := range operators {
			if strings.HasPrefix(term, candidate) {
				operator = candidate
				term = strings.TrimSpace(term[len(candidate):])
				break
			}
		}
		version, width, err := ParseVersionWidth(term)
		if err != nil {
			return Constraint{}, err
		}
		constraint.terms = append(constraint.terms, constraintTerm{operator: operator, version: version, width: width})
	}
	return constraint, nil
}

func (c Constraint) String() string { return c.raw }

// Matches reports whether version satisfies every term.
func (c Constraint) Matches(version Version) bool {
	for _, term := range c.terms {
		if term.any {
			continue
		}
		order := version.Compare(term.version)
		switch term.operator {
		case "", "=", "==":
			if !withinWidth(version, term) {
				return false
			}
		case "!=":
			if withinWidth(version, term) {
				return false
			}
		case ">":
			if order <= 0 {
				return false
			}
		case "<":
			if order >= 0 {
				return false
			}
		case ">=":
			if order < 0 {
				return false
			}
		case "<=":
			if order > 0 {
				return false
			}
		case "^":
			if order < 0 || !compatibleUpper(term.version).After(version) {
				return false
			}
		case "~":
			if order < 0 || version.Major != term.version.Major || version.Minor != term.version.Minor {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// compatibleUpper is the exclusive upper bound of a caret range: the next
// major for >=1.0.0, the next minor for 0.x.y, the next patch for 0.0.y.
func compatibleUpper(term Version) Version {
	switch {
	case term.Major > 0:
		return Version{Major: term.Major + 1}
	case term.Minor > 0:
		return Version{Major: 0, Minor: term.Minor + 1}
	default:
		return Version{Major: 0, Minor: 0, Patch: term.Patch + 1}
	}
}

// After reports whether candidate is strictly greater than bound.
func (v Version) After(other Version) bool { return v.Compare(other) > 0 }

// withinWidth reports whether version equals the constraint over the components
// the constraint actually named, so "1.4" accepts 1.4.7 and "1.4.2" does not.
func withinWidth(version Version, term constraintTerm) bool {
	switch term.width {
	case 1:
		return version.Major == term.version.Major && version.Pre == ""
	case 2:
		return version.Major == term.version.Major && version.Minor == term.version.Minor && version.Pre == ""
	default:
		return version.Compare(term.version) == 0
	}
}

// ExtractVersion pulls a version out of a tool's own version banner. It walks
// the banner's whitespace-separated fields and returns the first one that parses
// as a version, ignoring a "v" prefix and surrounding punctuation. It returns
// ok=false when no field parses, so the caller reports that instead of guessing.
//
// A banner whose first number is not the tool's version (a build year, say) is
// misread; that is why a manifest that must be exact should name a full version
// and why an unparsable banner is reported rather than passed.
func ExtractVersion(output string) (Version, bool) {
	for _, field := range strings.Fields(output) {
		field = strings.Trim(field, "\"'`,:=()[]{}")
		field = strings.TrimPrefix(field, "v")
		field = strings.TrimPrefix(field, "V")
		if field == "" {
			continue
		}
		if version, err := ParseVersion(field); err == nil {
			return version, true
		}
	}
	return Version{}, false
}
