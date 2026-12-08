package toolchain

import (
	"errors"
	"strings"
	"testing"
)

func TestParseVersionAcceptsCommonToolStrings(t *testing.T) {
	for _, test := range []struct {
		text string
		want Version
	}{
		{text: "1.4.2", want: Version{Major: 1, Minor: 4, Patch: 2}},
		{text: "v1.4.2", want: Version{Major: 1, Minor: 4, Patch: 2}},
		{text: "1.4", want: Version{Major: 1, Minor: 4}},
		{text: "3", want: Version{Major: 3}},
		{text: " 2.0.1 ", want: Version{Major: 2, Minor: 0, Patch: 1}},
		{text: "1.4.2-rc.1", want: Version{Major: 1, Minor: 4, Patch: 2, Pre: "rc.1"}},
		{text: "0.0.9", want: Version{Major: 0, Minor: 0, Patch: 9}},
	} {
		got, err := ParseVersion(test.text)
		if err != nil || got != test.want {
			t.Fatalf("ParseVersion(%q) = %+v, %v; want %+v", test.text, got, err, test.want)
		}
	}
}

func TestParseVersionRejectsGarbage(t *testing.T) {
	for _, text := range []string{"", "   ", "latest", "1.4.2.3.4", "1..2", "abc", "1.4.x", "-1.2.3", "1.4.2;rm"} {
		if _, err := ParseVersion(text); err == nil {
			t.Fatalf("ParseVersion(%q) accepted garbage", text)
		}
	}
}

func TestVersionCompareOrdersPrereleaseBelowRelease(t *testing.T) {
	base := Version{Major: 1, Minor: 2, Patch: 3}
	if base.Compare(base) != 0 {
		t.Fatal("equal versions did not compare equal")
	}
	if base.Compare(Version{Major: 1, Minor: 3, Patch: 0}) >= 0 {
		t.Fatal("minor bump did not order higher")
	}
	if base.Compare(Version{Major: 0, Minor: 9, Patch: 9}) <= 0 {
		t.Fatal("major bump did not order higher")
	}
	pre := Version{Major: 1, Minor: 2, Patch: 3, Pre: "rc.1"}
	if base.Compare(pre) <= 0 || pre.Compare(base) >= 0 {
		t.Fatal("prerelease did not order below its release")
	}
}

func TestConstraintMatching(t *testing.T) {
	for _, test := range []struct {
		constraint string
		version    string
		want       bool
	}{
		{constraint: "1.4.2", version: "1.4.2", want: true},
		{constraint: "1.4.2", version: "1.4.3", want: false},
		{constraint: "=1.4", version: "1.4.7", want: true},
		{constraint: "==1.4", version: "1.5.0", want: false},
		{constraint: ">=1.4.0", version: "1.4.0", want: true},
		{constraint: ">=1.4.0", version: "1.3.9", want: false},
		{constraint: ">1.4.0", version: "1.4.0", want: false},
		{constraint: ">1.4.0", version: "1.4.1", want: true},
		{constraint: "<=2.0.0", version: "2.0.0", want: true},
		{constraint: "<2.0.0", version: "2.0.0", want: false},
		{constraint: "^1.4.2", version: "1.9.0", want: true},
		{constraint: "^1.4.2", version: "2.0.0", want: false},
		{constraint: "^0.2.3", version: "0.2.9", want: true},
		{constraint: "^0.2.3", version: "0.3.0", want: false},
		{constraint: "^0.0.3", version: "0.0.3", want: true},
		{constraint: "^0.0.3", version: "0.0.4", want: false},
		{constraint: "~1.4.2", version: "1.4.9", want: true},
		{constraint: "~1.4.2", version: "1.5.0", want: false},
		{constraint: "*", version: "9.9.9", want: true},
		{constraint: "any", version: "0.0.1", want: true},
		{constraint: ">=1.4, <2.0", version: "1.8.0", want: true},
		{constraint: ">=1.4, <2.0", version: "2.0.0", want: false},
		{constraint: ">=1.0, <1.1", version: "1.0.5", want: true},
	} {
		constraint, err := ParseConstraint(test.constraint)
		if err != nil {
			t.Fatalf("ParseConstraint(%q) refused: %v", test.constraint, err)
		}
		version, err := ParseVersion(test.version)
		if err != nil {
			t.Fatalf("ParseVersion(%q) refused: %v", test.version, err)
		}
		if got := constraint.Matches(version); got != test.want {
			t.Fatalf("constraint %q against %q = %v; want %v", test.constraint, test.version, got, test.want)
		}
	}
}

func TestConstraintRejectsUnparsableTerms(t *testing.T) {
	for _, text := range []string{"", "  ", "latest", ">=notaversion", "^", "1.4.2,", ",1.4.2", ">=1.4.2>=1.5", "1.4.2 rm"} {
		if _, err := ParseConstraint(text); err == nil {
			t.Fatalf("ParseConstraint(%q) accepted garbage", text)
		}
	}
}

func TestConstraintRejectsOversizedAndControlCharacterText(t *testing.T) {
	oversized := ">=" + strings.Repeat("1", MaxConstraintBytes)
	if _, err := ParseConstraint(oversized); !errors.Is(err, ErrConstraint) {
		t.Fatalf("oversized constraint accepted: %v", err)
	}
	for _, text := range []string{">=1.4\n", ">=1.\x004", "1.4\t"} {
		if _, err := ParseConstraint(text); !errors.Is(err, ErrConstraint) {
			t.Fatalf("constraint %q with a control character accepted: %v", text, err)
		}
	}
}

func TestExtractVersionFromToolOutput(t *testing.T) {
	for _, test := range []struct {
		output string
		want   Version
		ok     bool
	}{
		{output: "fixturetool 1.4.2", want: Version{Major: 1, Minor: 4, Patch: 2}, ok: true},
		{output: "fixturetool v2.1", want: Version{Major: 2, Minor: 1}, ok: true},
		{output: "fixturetool 3.0.0-rc.1 built abcdef", want: Version{Major: 3, Minor: 0, Patch: 0, Pre: "rc.1"}, ok: true},
		{output: "usage: fixturetool [options]", ok: false},
		{output: "", ok: false},
	} {
		got, ok := ExtractVersion(test.output)
		if ok != test.ok {
			t.Fatalf("ExtractVersion(%q) ok = %v; want %v", test.output, ok, test.ok)
		}
		if ok && got != test.want {
			t.Fatalf("ExtractVersion(%q) = %+v; want %+v", test.output, got, test.want)
		}
	}
}
